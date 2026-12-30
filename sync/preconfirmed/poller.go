package preconfirmed

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"sync/atomic"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/utils/log"
	"go.uber.org/zap"
)

// DataSource is the narrow surface the Poller needs from the wire side.
//
//go:generate mockgen -destination=../../mocks/mock_preconfirmed_data_source.go -package=mocks -mock_names DataSource=MockPreConfirmedDataSource github.com/NethermindEth/juno/sync/preconfirmed DataSource
type DataSource interface {
	PreConfirmedBlockLatest(
		ctx context.Context,
		identifier string,
		txCount uint64,
	) (starknet.PreConfirmedUpdate, uint64, error)
	PreConfirmedBlockByNumber(
		ctx context.Context,
		blockNumber uint64,
		identifier string,
		txCount uint64,
	) (starknet.PreConfirmedUpdate, error)
	Class(ctx context.Context, classHash *felt.ClassHash) (core.ClassDefinition, error)
}

// preConfirmedCapacity bounds the pre-confirmed hub on the ring backend (KindBroadcast);
// ignored by KindFeed. Each update is a cumulative snapshot that supersedes the last, so a
// lagged consumer wants the tip rather than history: 8 ticks of slack is ample.
const preConfirmedCapacity = 8

// Poller drives the pre-confirmed chain from a single goroutine.
//
// One tick reads as: poll the server's latest pre-confirmed, backfill any gap
// below it, then apply the latest. backfill runs only when the tip jumped ahead;
// it re-polls the old mostRecent with delta hints and the intermediate slots up
// to latest-1 as full blocks (capturing each slot's declared classes) and applies
// each. Same-height polls (latest matches our mostRecent) skip backfill and land
// in apply as delta / preserve / replace. Every applied pre-confirmed is published to out.
type Poller struct {
	dataSource         DataSource
	blockchain         *blockchain.Blockchain
	hub                broadcaster.BroadcastHub[*core.WithBloom[*pending.PreConfirmed]]
	out                broadcaster.Publisher[*core.WithBloom[*pending.PreConfirmed]]
	highestBlockHeader *atomic.Pointer[core.Header]
	interval           time.Duration
	listener           EventListener
	logger             log.StructuredLogger

	preConfirmedChain *ChainStorage
	requestSync       *RequestSync
}

// NewPoller builds a poller over dataSource. It ticks every [DefaultPollInterval] and serves
// [Poller.RequestPreConfirmedChain] reads from the stored chain, asking for a poll when that
// chain is older than [DefaultStaleAfter] and waiting at most [DefaultOnDemandWait] for it.
// Every poll is reported to the listener. highestBlockHeader gates polling to when the node is
// at the tip. See [Option] for overriding the defaults.
func NewPoller(
	dataSource DataSource,
	blockchain *blockchain.Blockchain,
	broadcasterKind broadcaster.Kind,
	highestBlockHeader *atomic.Pointer[core.Header],
	logger log.StructuredLogger,
	opts ...Option,
) *Poller {
	o := options{
		pollInterval: DefaultPollInterval,
		staleAfter:   DefaultStaleAfter,
		onDemandWait: DefaultOnDemandWait,
		listener:     &SelectiveListener{},
	}
	for _, opt := range opts {
		opt(&o)
	}

	hub := broadcaster.New[*core.WithBloom[*pending.PreConfirmed]](
		broadcaster.WithKind(broadcasterKind), broadcaster.WithCapacity(preConfirmedCapacity),
	)
	return &Poller{
		dataSource:         dataSource,
		blockchain:         blockchain,
		hub:                hub,
		out:                hub.NewPublisher(),
		highestBlockHeader: highestBlockHeader,
		interval:           o.pollInterval,
		listener:           o.listener,
		logger:             logger,

		preConfirmedChain: NewChainStorage(),
		requestSync:       NewRequestSync(o.staleAfter, o.onDemandWait),
	}
}

// Source exposes the pre-confirmed stream so each consumer subscribes with its own
// lag policy.
func (p *Poller) Source() broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]] {
	return p.hub
}

// RequestPreConfirmedChain returns the pre-confirmed chain. If current chain is older than
// [RequestSync.dataFreshnessTime], a new poll will return and it will block until the work is
// done. In case the works take longer than [RequestSync.requestWaitTime], it will stop waiting
// for the poll result (without interrupting) and return the current available chain.
// Use [Poller.ReadPreConfirmedChain] to read the stored chain without waiting.
func (p *Poller) RequestPreConfirmedChain() (ChainReader, error) {
	p.requestSync.Request()
	return p.ReadPreConfirmedChain()
}

// ReadPreConfirmedChain returns the stored pre-confirmed chain as it is, without polling and
// waiting for fresher data. See [Poller.RequestPreConfirmedChain].
func (p *Poller) ReadPreConfirmedChain() (ChainReader, error) {
	// note(rdr): maybe querying for the height here can be skipped, since this system
	// should be aware what is the latest block that was stored and if it is synced (the height)
	height, err := p.blockchain.Height()
	if err != nil {
		return ChainReader{}, err
	}

	snapshot := p.preConfirmedChain.SnapshotForBlock(height + 1)
	if snapshot.Length() > 0 {
		return snapshot, nil
	}

	head, err := p.blockchain.HeadsHeader()
	if err != nil {
		return ChainReader{}, err
	}

	emptyPreConfirmed, err := makeEmptyPreConfirmedForParent(p.blockchain, head)
	if err != nil {
		return ChainReader{}, err
	}

	return NewChain(&emptyPreConfirmed)
}

// Run polls the sequencer every interval and builds the pre-confirmed chain from it.
// If the blockchain is empty (pre-genesis) then it will wait until the genesis block
// is synced. It only stops on context cancellation.
func (p *Poller) Run(ctx context.Context) {
	if p.interval == 0 {
		p.logger.Info("Pre-confirmed block polling is disabled")
		return
	}
	ticker := time.NewTicker(p.interval)

	// Guard to prevent the poller from initially running when we are at the genesis
	// state. If the error is different than [db.ErrKeyNotFound] we assume the issue is
	// something else and continue execution.
	for {
		if _, err := p.blockchain.Height(); !errors.Is(err, db.ErrKeyNotFound) {
			break
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}

	p.requestSync.Start()
	defer p.requestSync.Stop()

	for {
		select {
		case <-ctx.Done():
			return

		case respCh := <-p.requestSync.ListenRequests():
			if err := p.PollOnce(ctx); err != nil {
				p.reportPollError(err)
				p.requestSync.SignalFailure(respCh)
				continue
			}
			p.requestSync.SignalSuccess(respCh)
			ticker.Reset(p.interval)

		case <-ticker.C:
			respCh := p.requestSync.SelfRequest()
			if err := p.PollOnce(ctx); err != nil {
				p.reportPollError(err)
				p.requestSync.SignalFailure(respCh)
				continue
			}
			p.requestSync.SignalSuccess(respCh)
		}
	}
}

// PollOnce fetches and applies pre-confirmed updates. Call it only from the poller goroutine
// or to drive a poller manually while Run is stopped.
func (p *Poller) PollOnce(ctx context.Context) error {
	height, err := p.blockchain.Height()
	if err != nil {
		return fmt.Errorf("reading chain height: %w", err)
	}
	p.preConfirmedChain.AdvanceTo(height + 1)
	if !p.atTip(height) {
		return nil
	}
	start := time.Now()

	oldestPreConf := height + 1
	chain := p.preConfirmedChain.SnapshotForBlock(oldestPreConf)

	var (
		mostRecent *pending.PreConfirmed
		identifier string
		txCount    uint64
	)
	fromBlock := oldestPreConf

	if chain.Length() > 0 {
		if mostRecent = chain.Head(); mostRecent != nil {
			fromBlock = mostRecent.Block.Number
			identifier = mostRecent.BlockIdentifier
			txCount = uint64(len(mostRecent.Block.Transactions))
		}
	}

	update, updateBlockNum, err := p.dataSource.PreConfirmedBlockLatest(ctx, identifier, txCount)
	if err != nil {
		if errors.Is(err, feeder.ErrPreConfirmedBlockNotFound) {
			p.logger.Debug("No pre-confirmed block in gateway window; skipping tick",
				zap.Error(err),
			)
			p.listener.OnPollFailed(FailureNotFound)
			return nil
		}
		return fmt.Errorf("polling latest pre-confirmed: %w", err)
	}

	// NoChange and Delta both imply the server's identifier matched ours,
	// which means the same block (block_identifier is per-block-round).
	// Delta carries block_number on the wire; NoChange may omit it. Falling
	// back to fromBlock is only required for NoChange, but we keep Delta in
	// the switch as a defensive guard in case the wire ever omits it.
	switch update.(type) {
	case starknet.PreConfirmedNoChange, starknet.PreConfirmedDeltaUpdate:
		updateBlockNum = fromBlock
	}

	if updateBlockNum > fromBlock {
		p.logger.Debug("Backfilling pre-confirmed blocks",
			zap.Uint64("fromBlock", fromBlock),
			zap.Uint64("toBlock", updateBlockNum),
		)
		p.listener.OnBackfill(updateBlockNum - fromBlock)
		err = p.backfill(
			ctx, oldestPreConf, mostRecent, fromBlock, identifier, txCount, updateBlockNum,
		)
		if err != nil {
			if errors.Is(err, feeder.ErrPreConfirmedBlockNotFound) {
				p.logger.Debug("Pre-confirmed block left the gateway window; skipping backfill",
					zap.Uint64("fromBlock", fromBlock),
					zap.Uint64("toBlock", updateBlockNum),
					zap.Error(err),
				)
				p.listener.OnPollFailed(FailureNotFound)
				return nil
			}
			return fmt.Errorf(
				"backfilling from %d to %d: %w",
				fromBlock, updateBlockNum, err,
			)
		}
	}

	// txCount is mostRecent's tx count; it's only semantically valid as
	// baseTxCount when blockNumber == mostRecent.Block.Number (Delta replay
	// onto the same block we already had). On a forward jump the server saw
	// an identifier mismatch and returned a Full update, whose ApplyUpdate
	// path ignores baseTxCount — so the stale value is harmless under current
	// semantics. Revisit if ApplyUpdate grows a branch that reads baseTxCount
	// for non-Delta updates.
	if err = p.apply(update, updateBlockNum, txCount, oldestPreConf, nil); err != nil {
		return err
	}
	p.listener.OnPollSucceeded(updateKind(update), time.Since(start))
	return nil
}

// backfill fills the gap [fromBlock, endExclusive), applying each slot with its own
// declared classes so they land on the exact block that declares them. The old tip
// (fromBlock) is re-polled with delta hints, resolving classes from both currentHead (the
// stored old tip, needed to recover classes it declared while it was the tip) and the
// re-poll; the intermediate slots are polled as full blocks. The caller decides when
// backfill is needed; it performs no gap check.
func (p *Poller) backfill(
	ctx context.Context,
	oldestPreConf uint64,
	currentHead *pending.PreConfirmed,
	fromBlockNum uint64,
	identifier string,
	txCount uint64,
	endExclusive uint64,
) error {
	update, err := p.dataSource.PreConfirmedBlockByNumber(ctx, fromBlockNum, identifier, txCount)
	if err != nil {
		return fmt.Errorf("polling pre-confirmed for number %d: %w", fromBlockNum, err)
	}
	newClasses, err := p.fetchDeclaredClasses(ctx, currentHead, update)
	if err != nil {
		return fmt.Errorf("fetching declared classes for pre-confirmed %d: %w", fromBlockNum, err)
	}
	if err := p.apply(update, fromBlockNum, txCount, oldestPreConf, newClasses); err != nil {
		return fmt.Errorf("applying pre-confirmed at %d: %w", fromBlockNum, err)
	}

	for n := fromBlockNum + 1; n < endExclusive; n++ {
		update, err := p.dataSource.PreConfirmedBlockByNumber(ctx, n, "", 0)
		if err != nil {
			return fmt.Errorf("polling pre-confirmed for number %d: %w", n, err)
		}
		newClasses, err := p.fetchDeclaredClasses(ctx, nil, update)
		if err != nil {
			return fmt.Errorf("fetching declared classes for pre-confirmed %d: %w", n, err)
		}
		if err := p.apply(update, n, 0, oldestPreConf, newClasses); err != nil {
			return fmt.Errorf("applying pre-confirmed at %d: %w", n, err)
		}
	}
	return nil
}

// apply writes the update to storage and publishes the affected entry. newClasses
// carries the declared-class definitions to register on the stored entry; backfill
// supplies them for each slot it applies, and the tick's apply of the latest passes
// nil. Returns an error on apply failure so callers can abort mid-fill.
func (p *Poller) apply(
	update starknet.PreConfirmedUpdate,
	blockNumber uint64,
	baseTxCount uint64,
	oldestPreConf uint64,
	newClasses map[felt.ClassHash]core.ClassDefinition,
) error {
	applied, err := p.preConfirmedChain.ApplyUpdate(
		update, blockNumber, baseTxCount, oldestPreConf, newClasses,
	)
	if err != nil {
		return fmt.Errorf("applying pre-confirmed update at block %d: %w", blockNumber, err)
	}
	// A NoChange only ever registers freshly-fetched classes during backfill's re-poll
	// of the old tip (still the stored tip at that point); nothing changed for feed
	// consumers, so it must not publish even though ApplyUpdate returns the touched entry.
	if _, isNoChange := update.(starknet.PreConfirmedNoChange); isNoChange {
		return nil
	}
	if applied != nil {
		p.out.Send(applied)
	}

	return nil
}

// fetchDeclaredClasses fetches the definitions of every class declared by update and,
// for a delta or no-change re-poll that continues storedTip's round, by storedTip too,
// keyed by class hash. It assumes declared hashes are distinct across these sources.
// storedTip is nil for a fresh slot with no prior stored view. Returns nil when nothing
// is declared.
func (p *Poller) fetchDeclaredClasses(
	ctx context.Context,
	storedTip *pending.PreConfirmed,
	update starknet.PreConfirmedUpdate,
) (map[felt.ClassHash]core.ClassDefinition, error) {
	// A delta or no-change re-poll continues storedTip's round, so the classes it already
	// declared belong to this same block; a full block is a fresh round carrying only its
	// own.
	var storedStateDiff *core.StateDiff
	switch update.(type) {
	case starknet.PreConfirmedDeltaUpdate, starknet.PreConfirmedNoChange:
		if storedTip != nil {
			storedStateDiff = storedTip.StateUpdate.StateDiff
		}
	}

	var updateStateDiffs []*starknet.StateDiff
	switch u := update.(type) {
	case starknet.PreConfirmedBlock:
		updateStateDiffs = u.TransactionStateDiffs
	case starknet.PreConfirmedDeltaUpdate:
		updateStateDiffs = u.TransactionStateDiffs
	}

	declaredCount := declaredClassCount(storedStateDiff, updateStateDiffs)
	if declaredCount == 0 {
		return nil, nil
	}

	classes := make(map[felt.ClassHash]core.ClassDefinition, declaredCount)
	for classHash := range declaredClassHashes(storedStateDiff, updateStateDiffs) {
		class, err := p.dataSource.Class(ctx, classHash)
		if err != nil {
			return nil, fmt.Errorf("fetching class %s: %w", classHash, err)
		}
		classes[*classHash] = class
	}
	return classes, nil
}

// declaredClassHashes yields every class hash declared across the stored and update state
// diffs, in stored-then-update order.
func declaredClassHashes(
	storedStateDiff *core.StateDiff,
	updateStateDiffs []*starknet.StateDiff,
) iter.Seq[*felt.ClassHash] {
	return func(yield func(*felt.ClassHash) bool) {
		if storedStateDiff != nil {
			for _, classHash := range storedStateDiff.DeclaredV0Classes {
				if !yield(classHash) {
					return
				}
			}
			for classHash := range storedStateDiff.DeclaredV1Classes {
				if !yield((*felt.ClassHash)(&classHash)) {
					return
				}
			}
		}
		for _, stateDiff := range updateStateDiffs {
			for _, classHash := range stateDiff.OldDeclaredContracts {
				if !yield(classHash) {
					return
				}
			}
			for i := range stateDiff.DeclaredClasses {
				if !yield((*felt.ClassHash)(stateDiff.DeclaredClasses[i].ClassHash)) {
					return
				}
			}
		}
	}
}

// declaredClassCount counts the classes declared across the stored and update state diffs.
// A class is declared at most once, so the sum is exact and sizes the fetch map without
// growing it.
func declaredClassCount(
	storedStateDiff *core.StateDiff,
	updateStateDiffs []*starknet.StateDiff,
) int {
	count := 0
	if storedStateDiff != nil {
		count += len(storedStateDiff.DeclaredV0Classes) + len(storedStateDiff.DeclaredV1Classes)
	}
	for _, stateDiff := range updateStateDiffs {
		count += len(stateDiff.OldDeclaredContracts) + len(stateDiff.DeclaredClasses)
	}
	return count
}

func (p *Poller) atTip(headNum uint64) bool {
	highest := p.highestBlockHeader.Load()
	return highest != nil && highest.Number <= headNum
}

func makeEmptyPreConfirmedForParent(
	bcReader blockchain.Reader,
	latestHeader *core.Header,
) (pending.PreConfirmed, error) {
	receipts := make([]*core.TransactionReceipt, 0)
	preConfirmedBlock := &core.Block{
		// pre_confirmed block does not have parent hash
		Header: &core.Header{
			SequencerAddress: latestHeader.SequencerAddress,
			Number:           latestHeader.Number + 1,
			Timestamp:        uint64(time.Now().Unix()),
			ProtocolVersion:  latestHeader.ProtocolVersion,
			L1GasPriceETH:    latestHeader.L1GasPriceETH,
			L1GasPriceSTRK:   latestHeader.L1GasPriceSTRK,
			L2GasPrice:       latestHeader.L2GasPrice,
			L1DataGasPrice:   latestHeader.L1DataGasPrice,
			L1DAMode:         latestHeader.L1DAMode,
		},
		Transactions: make([]core.Transaction, 0),
		Receipts:     receipts,
	}

	stateDiff, err := makeStateDiffForEmptyBlock(bcReader, latestHeader.Number+1)
	if err != nil {
		return pending.PreConfirmed{}, err
	}

	preConfirmed := pending.PreConfirmed{
		Block: preConfirmedBlock,
		StateUpdate: &core.StateUpdate{
			StateDiff: stateDiff,
		},
		NewClasses:            make(map[felt.ClassHash]core.ClassDefinition, 0),
		TransactionStateDiffs: make([]*core.StateDiff, 0),
		BlockIdentifier:       feeder.PreConfirmedBlankIdentifier,
	}

	return preConfirmed, nil
}

// makeStateDiffForEmptyBlock constructs a minimal state diff for an empty block.
// It optionally writes a historical block hash mapping when blockNumber >= blockHashLag.
func makeStateDiffForEmptyBlock(bc blockchain.Reader, blockNumber uint64) (*core.StateDiff, error) {
	stateDiff := &core.StateDiff{
		StorageDiffs:      make(map[felt.Address]map[felt.Felt]*felt.Felt, 1),
		Nonces:            make(map[felt.Address]*felt.Felt, 0),
		DeployedContracts: make(map[felt.Address]*felt.ClassHash, 0),
		DeclaredV0Classes: make([]*felt.ClassHash, 0),
		DeclaredV1Classes: make(map[felt.SierraClassHash]*felt.CasmClassHash, 0),
		ReplacedClasses:   make(map[felt.Address]*felt.ClassHash, 0),
		MigratedClasses:   make(map[felt.SierraClassHash]felt.CasmClassHash, 0),
	}

	if blockNumber < core.BlockHashLag {
		return stateDiff, nil
	}

	targetBlock := blockNumber - core.BlockHashLag
	blockHash, err := bc.BlockHeaderHashByNumber(targetBlock)
	if err != nil {
		return nil, err
	}

	stateDiff.StorageDiffs[*core.BlockHashStorageContract] = map[felt.Felt]*felt.Felt{
		felt.FromUint64[felt.Felt](targetBlock): blockHash,
	}
	return stateDiff, nil
}

func (p *Poller) reportPollError(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}

	if errors.Is(err, feeder.ErrRateLimited) {
		p.logger.Debug(
			"Pre-confirmed polling rate limited; retrying next tick", zap.Error(err),
		)
		p.listener.OnPollFailed(FailureRateLimited)
		return
	}

	p.logger.Warn("Pre-confirmed polling failed", zap.Error(err))
	p.listener.OnPollFailed(FailureError)
}

// updateKind names update for [EventListener.OnPollSucceeded].
func updateKind(update starknet.PreConfirmedUpdate) string {
	switch update.(type) {
	case starknet.PreConfirmedNoChange:
		return UpdateNoChange
	case starknet.PreConfirmedDeltaUpdate:
		return UpdateDelta
	default:
		return UpdateFull
	}
}
