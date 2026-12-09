package l1

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/service"
	"github.com/NethermindEth/juno/utils/log"
	"go.uber.org/zap"
)

type Client struct {
	provider              L1StateProvider
	l2Chain               *blockchain.Blockchain
	logger                log.StructuredLogger
	network               *networks.Network
	resubscribeDelay      time.Duration
	pollFinalisedInterval time.Duration
	catchUpChunkSize      uint64
	nonFinalisedLogs      map[uint64]*StateUpdate
	listener              EventListener
	// scannedHeight is the highest L1 block whose logs eth_getLogs has
	// returned; 0 means none (L1 genesis holds no Starknet events).
	scannedHeight uint64
	committedHead *StateUpdate
}

var _ service.Service = (*Client)(nil)

// defaultCatchUpChunkSize is the L1 block range per eth_getLogs request.
const defaultCatchUpChunkSize uint64 = 1_000

const (
	heightCallTimeout    = 30 * time.Second
	filterCallTimeout    = 60 * time.Second
	subscribeCallTimeout = 30 * time.Second
)

// options holds configuration for constructing a l1 client.
type options struct {
	EventListener         EventListener
	ResubscribeDelay      time.Duration
	PollFinalisedInterval time.Duration
	// CatchUpChunkSize is the L1 block range per eth_getLogs request, both
	// for the startup catch-up scan and for the live reconciliation scan.
	CatchUpChunkSize uint64
}

// Option is a functional option for configuring l1 client options.
type Option func(*options)

func WithEventListener(l EventListener) Option {
	return func(o *options) { o.EventListener = l }
}

func WithResubscribeDelay(d time.Duration) Option {
	return func(o *options) { o.ResubscribeDelay = d }
}

// WithPollFinalisedInterval sets the time to wait before
// checking for an update to the finalised L1 block.
func WithPollFinalisedInterval(d time.Duration) Option {
	return func(o *options) { o.PollFinalisedInterval = d }
}

// WithCatchUpChunkSize sets the L1 block range per eth_getLogs request, both
// for the startup catch-up scan and for the live reconciliation scan.
func WithCatchUpChunkSize(size uint64) Option {
	return func(o *options) { o.CatchUpChunkSize = size }
}

func NewClient(
	provider L1StateProvider,
	chain *blockchain.Blockchain,
	logger log.StructuredLogger,
	opts ...Option,
) *Client {
	o := options{
		EventListener:         SelectiveListener{},
		ResubscribeDelay:      10 * time.Second,
		PollFinalisedInterval: time.Minute,
		CatchUpChunkSize:      defaultCatchUpChunkSize,
	}
	for _, opt := range opts {
		opt(&o)
	}
	return &Client{
		provider:              provider,
		l2Chain:               chain,
		logger:                logger,
		network:               chain.Network(),
		resubscribeDelay:      o.ResubscribeDelay,
		pollFinalisedInterval: o.PollFinalisedInterval,
		catchUpChunkSize:      o.CatchUpChunkSize,
		nonFinalisedLogs:      make(map[uint64]*StateUpdate),
		listener:              o.EventListener,
	}
}

// subscribeToUpdates subscribes to the settlement layer updates on an infinite loop
// until success is achieved. If context is cancelled, a nil subscription is returned.
func (c *Client) subscribeToUpdates(
	ctx context.Context, updateChan chan *StateUpdate,
) Subscription {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			c.logger.Debug(
				"Program stopped before resubscription was successful",
				zap.Error(ctx.Err()),
			)
			return nil
		case <-timer.C:
			// Bounded so an eth_subscribe the provider never answers is retried
			// instead of stalling the loop; the ctx only covers the handshake.
			subCtx, cancel := context.WithTimeout(ctx, subscribeCallTimeout)
			updateSub, err := c.provider.WatchStateUpdate(subCtx, updateChan)
			cancel()
			if err == nil {
				return updateSub
			}
			c.logger.Debug(
				"Failed to subscribe to L1 state updates",
				zap.Duration("tryAgainIn", c.resubscribeDelay),
				zap.Error(err),
			)
			timer.Reset(c.resubscribeDelay)
		}
	}
}

// errChainIDMismatch marks an L1/L2 network mismatch: a misconfiguration that
// retrying cannot fix, so ensureChainID treats it as fatal. (Supporting custom
// forked Starknet networks would mean warning here instead of erroring.)
var errChainIDMismatch = errors.New("mismatched network id between L1 and L2")

// ensureChainID checks the L1 node is on the expected network, retrying on
// transient failures until a valid response is received or context is canceled.
func (c *Client) ensureChainID(ctx context.Context) error {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			switch err := c.checkChainID(ctx); {
			case err == nil:
				return nil
			case errors.Is(err, errChainIDMismatch):
				return err
			case ctx.Err() != nil:
				// Cancelled mid-probe: return the real cause, don't warn.
				return ctx.Err()
			default:
				c.logger.Warn(
					"Failed to verify L1 chain ID, retrying",
					zap.Duration("tryAgainIn", c.resubscribeDelay),
					zap.Error(err),
				)
				timer.Reset(c.resubscribeDelay)
			}
		}
	}
}

// checkChainID runs a single chain-ID verification attempt (no retry); the
// one-shot CatchUpL1Head migration path relies on it failing fast.
func (c *Client) checkChainID(ctx context.Context) error {
	const chainIDCheckTimeout = 30 * time.Second
	ctx, cancel := context.WithTimeout(ctx, chainIDCheckTimeout)
	defer cancel()

	l1ChainID, err := c.provider.ChainID(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf(
				"eth_chainId did not respond within %s; is --eth-node a valid Ethereum L1 RPC URL?",
				chainIDCheckTimeout,
			)
		}
		return fmt.Errorf("retrieving Ethereum chain ID: %w", err)
	}

	expectedL1ChainID := c.network.L1ChainID
	if l1ChainID.Cmp(expectedL1ChainID) == 0 {
		return nil
	}

	return fmt.Errorf(
		"%w. L2 network is %s; is --eth-node pointing to the right network?",
		errChainIDMismatch, c.network.String(),
	)
}

// Run fetches and writes the latest L1 head to the database. Then, it tracks live updates until
// context is cancelled.
func (c *Client) Run(ctx context.Context) error {
	defer c.provider.Close()
	if err := c.ensureChainID(ctx); err != nil {
		// A cancelled context means we're shutting down
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return err
	}

	// catchUpL1HeadUpdates is best-effort: a backward eth_getLogs scan can fail
	// on free-tier RPC providers that cap range size or rate-limit. On failure
	// we skip catch-up and proceed straight to the live subscription — the L1
	// head will lag until the next on-chain LogStateUpdate is observed, which
	// is acceptable rather terminating the execution.
	if err := c.catchUpL1HeadUpdates(ctx); err != nil {
		c.logger.Warn(
			"L1 head catch-up failed; resuming with live subscription only",
			zap.Error(err),
		)
	}

	return c.watchL1StateUpdates(ctx)
}

// CatchUpL1Head fetches and writes the latest L1 head to the database. Contrary to [Client.Run]
// it doesn't track live updates and finishes on the spot. The client must not be re-used after.
func (c *Client) CatchUpL1Head(ctx context.Context) error {
	defer c.provider.Close()
	if err := c.checkChainID(ctx); err != nil {
		return err
	}

	return c.catchUpL1HeadUpdates(ctx)
}

// watchL1StateUpdates subscribes and receives the state updates.
func (c *Client) watchL1StateUpdates(ctx context.Context) error {
	c.logger.Info("Subscribing to L1 updates...")

	// note(rdr): 128 is an arbitrary value
	const buffer = 128
	updateCh := make(chan *StateUpdate, buffer)

	sub := c.subscribeToUpdates(ctx, updateCh)
	if sub == nil {
		return nil
	}

	c.logger.Info("Subscribed to L1 updates")
	// Covers events mined between the catch-up scan and the subscription.
	c.reconcile(ctx)

	return c.receiveL1StateUpdates(ctx, sub, updateCh)
}

// receiveL1StateUpdates receives all the state updates and applies them. If there is an error
// it attempts to resubscribe.
func (c *Client) receiveL1StateUpdates(
	ctx context.Context,
	sub Subscription,
	updateCh chan *StateUpdate,
) error {
	ticker := time.NewTicker(c.pollFinalisedInterval)
	defer ticker.Stop()
	defer func() {
		if sub != nil {
			sub.Unsubscribe()
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case stateUpdate := <-updateCh:
			c.applyStateUpdate(stateUpdate)
		case err := <-sub.Err():
			c.logger.Debug("L1 update subscription failed, resubscribing", zap.Error(err))
			sub.Unsubscribe()
			sub = c.subscribeToUpdates(ctx, updateCh)
			if sub == nil {
				return nil
			}
			c.logger.Info("Resubscribed to L1 updates")
			c.reconcile(ctx)
		case <-ticker.C:
			c.reconcile(ctx)
			if err := c.pollL1Head(ctx); err != nil {
				return err
			}
		}
	}
}

// applyStateUpdate merges a StateUpdate (from either the forward
// subscription or the historical filter) into nonFinalisedLogs. A removed
// log clears all entries at or above its L1 block number.
func (c *Client) applyStateUpdate(stateUpdate *StateUpdate) {
	c.logger.Debug(
		"Received L1 state update",
		zap.Uint64("l2Block", stateUpdate.L2BlockNumber),
		zap.String("stateRoot", stateUpdate.StateRoot.ShortString()),
		zap.String("l2BlockHash", stateUpdate.L2BlockHash.ShortString()),
	)
	if stateUpdate.Removed {
		for l1BlockNumber := range c.nonFinalisedLogs {
			if l1BlockNumber >= stateUpdate.L1RefHeight {
				delete(c.nonFinalisedLogs, l1BlockNumber)
			}
		}
		// Rescan the replaced blocks in case the subscription drops before
		// delivering their new canonical logs.
		if stateUpdate.L1RefHeight > 0 && stateUpdate.L1RefHeight <= c.scannedHeight {
			c.scannedHeight = stateUpdate.L1RefHeight - 1
		}
	} else {
		c.nonFinalisedLogs[stateUpdate.L1RefHeight] = stateUpdate
	}
}

// catchUpL1HeadUpdates performs a backward scan of historical LogStateUpdate
// events emitted while the node was offline (or before it ever ran), populating
// nonFinalisedLogs so that the first setL1Head call can write an L1 head
// without waiting for the next forward event. The scan walks back from
// LatestHeight in chunks of catchUpChunkSize until at least one finalised event
// is captured if any exists in the scanned range.
//
// On a mid-scan error the function returns without rolling back: entries
// already merged into nonFinalisedLogs are real on-chain events and remain
// usable by setL1Head and by the live subscription that runs afterward. The
// caller (Run) treats the error as best-effort and proceeds to the live
// subscription, so the partial state is an additive head-start, not a leak.
func (c *Client) catchUpL1HeadUpdates(ctx context.Context) error {
	latestCtx, cancelLatest := context.WithTimeout(ctx, heightCallTimeout)
	latest, err := c.provider.LatestHeight(latestCtx)
	cancelLatest()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf(
				"eth_blockNumber did not respond within %s; is --eth-node responsive?",
				heightCallTimeout,
			)
		}
		return fmt.Errorf("failed to get latest height: %w", err)
	}

	finalisedCtx, cancelFinalised := context.WithTimeout(ctx, heightCallTimeout)
	finalised, err := c.provider.FinalisedHeight(finalisedCtx)
	cancelFinalised()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf(
				`eth_getBlockByNumber("finalized") did not respond within %s; `+
					`does --eth-node support the finalized block tag?`,
				heightCallTimeout,
			)
		}
		return fmt.Errorf("failed to get finalised height: %w", err)
	}

	c.logger.Info(
		"L1 catch-up starting",
		zap.Uint64("latest", latest),
		zap.Uint64("finalised", finalised),
		zap.Uint64("chunkSize", c.catchUpChunkSize),
	)

	var chunks, total int
	foundFinalised := false
	to := latest
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var from uint64
		if to+1 > c.catchUpChunkSize {
			from = to + 1 - c.catchUpChunkSize
		}
		filterCtx, cancelFilter := context.WithTimeout(ctx, filterCallTimeout)
		events, err := c.provider.FilterStateUpdate(filterCtx, from, to)
		cancelFilter()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return fmt.Errorf(
					"eth_getLogs did not respond within %s; is --eth-node responsive?",
					filterCallTimeout,
				)
			}
			return err
		}
		chunks++
		total += len(events)
		for _, ev := range events {
			c.applyStateUpdate(ev)
			if ev.L1RefHeight <= finalised {
				foundFinalised = true
			}
		}
		// The first chunk ends at latest, so the forward scan resumes there.
		c.scannedHeight = max(c.scannedHeight, to)
		// Stop once we've captured at least one finalised event (so setL1Head
		// has something to commit) or we've walked back to genesis.
		if foundFinalised || from == 0 {
			c.logger.Info(
				"L1 catch-up complete",
				zap.Int("chunks", chunks),
				zap.Int("events", total),
				zap.Int("nonFinalisedLogs", len(c.nonFinalisedLogs)),
				zap.Bool("foundFinalised", foundFinalised),
			)
			return c.setL1Head(ctx)
		}
		to = from - 1
	}
}

// reconcile fetches the LogStateUpdate events the subscription may have
// missed (a resubscribe gap, or a subscription that went silent). It is
// best-effort: a failure leaves scannedHeight in place for the next tick.
func (c *Client) reconcile(ctx context.Context) {
	if err := c.scanForward(ctx); err != nil && ctx.Err() == nil {
		c.logger.Warn(
			"L1 reconciliation scan failed, retrying on next poll",
			zap.Uint64("scannedHeight", c.scannedHeight),
			zap.Error(err),
		)
	}
}

// scanForward may re-apply events the subscription delivered; that is harmless
// because nonFinalisedLogs is keyed by L1 block.
func (c *Client) scanForward(ctx context.Context) error {
	latestCtx, cancelLatest := context.WithTimeout(ctx, heightCallTimeout)
	latest, err := c.provider.LatestHeight(latestCtx)
	cancelLatest()
	if err != nil {
		return fmt.Errorf("failed to get latest height: %w", err)
	}

	from := c.scannedHeight + 1
	if c.scannedHeight == 0 {
		// Catch-up never reached latest; look back one chunk, not to genesis.
		from = 0
		if latest+1 > c.catchUpChunkSize {
			from = latest + 1 - c.catchUpChunkSize
		}
	}
	for from <= latest {
		to := min(from+c.catchUpChunkSize-1, latest)
		filterCtx, cancelFilter := context.WithTimeout(ctx, filterCallTimeout)
		events, err := c.provider.FilterStateUpdate(filterCtx, from, to)
		cancelFilter()
		if err != nil {
			return err
		}
		for _, ev := range events {
			c.applyStateUpdate(ev)
		}
		c.scannedHeight = to
		from = to + 1
	}
	return nil
}

func (c *Client) fetchFinalisedHeight(ctx context.Context) (uint64, error) {
	callCtx, cancel := context.WithTimeout(ctx, heightCallTimeout)
	defer cancel()
	return c.provider.FinalisedHeight(callCtx)
}

// finalisedHeight blocks until the L1 finalised height is retrieved. If
// context is cancelled, returns false
func (c *Client) finalisedHeight(ctx context.Context) (uint64, bool) {
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return 0, false
		case <-timer.C:
			finalisedHeight, err := c.fetchFinalisedHeight(ctx)
			if err == nil {
				return finalisedHeight, true
			}
			c.logger.Debug(
				"Failed to retrieve L1 finalised height, retrying...",
				zap.Error(err),
			)
			timer.Reset(c.resubscribeDelay)
		}
	}
}

// setL1Head retries until the finalised height is known; the one-shot
// catch-up paths rely on it to write a head before returning.
func (c *Client) setL1Head(ctx context.Context) error {
	finalisedHeight, found := c.finalisedHeight(ctx)
	if !found {
		return nil
	}
	return c.commitL1Head(finalisedHeight)
}

// pollL1Head makes one attempt per tick, so a failing "finalized" call
// cannot keep the receive loop from draining updates and resubscribing.
func (c *Client) pollL1Head(ctx context.Context) error {
	finalisedHeight, err := c.fetchFinalisedHeight(ctx)
	if err != nil {
		c.logger.Debug(
			"Failed to retrieve L1 finalised height, retrying on next poll",
			zap.Error(err),
		)
		return nil
	}
	return c.commitL1Head(finalisedHeight)
}

func (c *Client) commitL1Head(finalisedHeight uint64) error {
	// Get max finalised Starknet head.
	var maxFinalisedNumber uint64
	var maxFinalisedHead *StateUpdate
	for l1BlockNumber := range c.nonFinalisedLogs {
		if l1BlockNumber <= finalisedHeight {
			if l1BlockNumber >= maxFinalisedNumber {
				maxFinalisedNumber = l1BlockNumber
				maxFinalisedHead = c.nonFinalisedLogs[maxFinalisedNumber]
			}
			delete(c.nonFinalisedLogs, l1BlockNumber)
		}
	}

	// No finalised logs.
	if maxFinalisedHead == nil {
		return nil
	}
	// A reconciliation scan can return events at or below the committed head;
	// L2 block numbers only grow on L1, so this keeps the head monotonic.
	if c.committedHead != nil && maxFinalisedHead.L2BlockNumber <= c.committedHead.L2BlockNumber {
		return nil
	}

	head := &core.L1Head{
		BlockNumber: maxFinalisedHead.L2BlockNumber,
		BlockHash:   &maxFinalisedHead.L2BlockHash,
		StateRoot:   &maxFinalisedHead.StateRoot,
	}
	if err := c.l2Chain.SetL1Head(head); err != nil {
		return fmt.Errorf(
			"setting l1 head for block %d and state root %s: %w",
			head.BlockNumber, head.StateRoot.String(), err,
		)
	}
	c.committedHead = maxFinalisedHead
	c.listener.OnNewL1Head(head)
	c.logger.Info(
		"Updated l1 head",
		zap.Uint64("blockNumber", head.BlockNumber),
		zap.String("blockHash", head.BlockHash.ShortString()),
		zap.String("stateRoot", head.StateRoot.ShortString()),
	)

	return nil
}
