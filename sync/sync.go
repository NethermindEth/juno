package sync

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	stdsync "sync"
	"sync/atomic"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	junoplugin "github.com/NethermindEth/juno/plugin"
	"github.com/NethermindEth/juno/service"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/sourcegraph/conc/stream"
	"go.uber.org/zap"
)

var (
	_ service.Service = (*Synchronizer)(nil)
	_ Reader          = (*Synchronizer)(nil)
)

const (
	OpVerify = "verify"
	OpStore  = "store"
	OpFetch  = "fetch"

	// Wait ops time how long a finished block waits before the next stage takes it.
	// Blocks leave each stage in order, so a block waits for all blocks before it,
	// and for free space in the queue of the next stage.
	OpFetchWait  = "fetchWait"
	OpVerifyWait = "verifyWait"

	// Reorg-check ops, one per exit level of isReverting: resolved from the
	// local height alone, after fetching the remote head, or only after also
	// reading the local header for a hash comparison.
	OpReorgCheckFast   = "reorgCheckFast"
	OpReorgCheckRemote = "reorgCheckRemote"
	OpReorgCheckLocal  = "reorgCheckLocal"
)

// Stream capacities bound each hub on the ring backend (KindBroadcast); ignored
// by KindFeed.
const (
	newHeadsCapacity = 64
	reorgsCapacity   = 16
)

// ReorgBlockRange represents data about reorganised blocks, starting and ending block number and hash
type ReorgBlockRange struct {
	// StartBlockHash is the hash of the first known block of the orphaned chain
	StartBlockHash *felt.Felt
	// StartBlockNum is the number of the first known block of the orphaned chain
	StartBlockNum uint64
	// The last known block of the orphaned chain
	EndBlockHash *felt.Felt
	// Number of the last known block of the orphaned chain
	EndBlockNum uint64
}

// Todo: Since this is also going to be implemented by p2p package we should move this interface to node package
//
//go:generate mockgen -destination=../mocks/mock_synchronizer.go -package=mocks -mock_names Reader=MockSyncReader github.com/NethermindEth/juno/sync Reader
type Reader interface {
	StartingBlockHeader() (*core.Header, error)
	HighestBlockHeader() *core.Header
	NewHeadsSource() broadcaster.SubscribableSource[*core.WithBloom[*core.Block]]
	ReorgsSource() broadcaster.SubscribableSource[*ReorgBlockRange]
	PreConfirmedSource() broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]]
	// ReadPreConfirmedChain returns the stored pre-confirmed chain
	ReadPreConfirmedChain() (preconfirmed.ChainReader, error)
	// RequestPreConfirmedChain returns the pre-confirmed chain, polling for fresher data if
	// the stored one is stale. It can block for a while doing so.
	RequestPreConfirmedChain() (preconfirmed.ChainReader, error)
}

// This is temporary and will be removed once the p2p synchronizer implements this interface.
type NoopSynchronizer struct{}

func (n *NoopSynchronizer) StartingBlockHeader() (*core.Header, error) {
	return nil, errors.New("StartingBlockHeader() not implemented")
}

func (n *NoopSynchronizer) HighestBlockHeader() *core.Header {
	return nil
}

func (n *NoopSynchronizer) NewHeadsSource() broadcaster.SubscribableSource[*core.WithBloom[*core.Block]] { //nolint:lll // generic type
	return broadcaster.New[*core.WithBloom[*core.Block]]()
}

func (n *NoopSynchronizer) ReorgsSource() broadcaster.SubscribableSource[*ReorgBlockRange] {
	return broadcaster.New[*ReorgBlockRange]()
}

func (n *NoopSynchronizer) PreConfirmedSource() (
	source broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]],
) {
	return broadcaster.New[*core.WithBloom[*pending.PreConfirmed]]()
}

func (n *NoopSynchronizer) RequestPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return preconfirmed.ChainReader{}, pending.ErrPreConfirmedNotFound
}

func (n *NoopSynchronizer) ReadPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return preconfirmed.ChainReader{}, pending.ErrPreConfirmedNotFound
}

// options carries the optional Synchronizer settings; see [Option].
type options struct {
	preConfirmed       []preconfirmed.Option
	readOnlyBlockchain bool
	broadcasterKind    broadcaster.Kind
	stopAtBlock        uint64
}

// WithBroadcasterKind selects the backend for the synchronizer's event hubs.
// Defaults to broadcaster.KindFeed.
func WithBroadcasterKind(kind broadcaster.Kind) Option {
	return func(o *options) { o.broadcasterKind = kind }
}

// Option is a functional option for configuring a Synchronizer.
type Option func(*options)

// WithPreConfirmed configures the pre-confirmed poller; see [preconfirmed.Option]. Repeated
// calls accumulate, with later options winning over earlier ones.
func WithPreConfirmed(opts ...preconfirmed.Option) Option {
	return func(o *options) { o.preConfirmed = append(o.preConfirmed, opts...) }
}

// WithReadOnlyBlockchain stops the synchronizer from writing to the blockchain.
func WithReadOnlyBlockchain(readOnly bool) Option {
	return func(o *options) { o.readOnlyBlockchain = readOnly }
}

// WithStopAtBlock makes Run return once the given block is stored, without fetching any later
// block; zero syncs forever.
func WithStopAtBlock(number uint64) Option {
	return func(o *options) { o.stopAtBlock = number }
}

// Synchronizer fetches blocks from its DataSource and stores them in the blockchain
type Synchronizer struct {
	blockchain          *blockchain.Blockchain
	readOnlyBlockchain  bool
	dataSource          DataSource
	startingBlockNumber atomic.Pointer[uint64]
	startingBlockHeader atomic.Pointer[core.Header]
	highestBlockHeader  atomic.Pointer[core.Header]
	newHeadsHub         broadcaster.BroadcastHub[*core.WithBloom[*core.Block]]
	newHeadsPub         broadcaster.Publisher[*core.WithBloom[*core.Block]]
	reorgHub            broadcaster.BroadcastHub[*ReorgBlockRange]
	reorgPub            broadcaster.Publisher[*ReorgBlockRange]

	logger   log.StructuredLogger
	listener EventListener

	preConfirmedPoller *preconfirmed.Poller

	stopAtBlock uint64 // If zero, sync never stops
	catchUpMode bool
	plugin      junoplugin.JunoPlugin

	currReorg *ReorgBlockRange // If nil, no reorg is happening
}

func New(
	blockchain *blockchain.Blockchain,
	dataSource DataSource,
	preConfirmedSource preconfirmed.DataSource,
	logger log.StructuredLogger,
	opts ...Option,
) *Synchronizer {
	cfg := options{}
	for _, opt := range opts {
		opt(&cfg)
	}

	newHeadsHub := broadcaster.New[*core.WithBloom[*core.Block]](
		broadcaster.WithKind(cfg.broadcasterKind), broadcaster.WithCapacity(newHeadsCapacity),
	)
	reorgHub := broadcaster.New[*ReorgBlockRange](
		broadcaster.WithKind(cfg.broadcasterKind), broadcaster.WithCapacity(reorgsCapacity),
	)
	s := &Synchronizer{
		blockchain:         blockchain,
		readOnlyBlockchain: cfg.readOnlyBlockchain,
		dataSource:         dataSource,
		newHeadsHub:        newHeadsHub,
		newHeadsPub:        newHeadsHub.NewPublisher(),
		reorgHub:           reorgHub,
		reorgPub:           reorgHub.NewPublisher(),
		stopAtBlock:        cfg.stopAtBlock,

		logger:   logger,
		listener: &SelectiveListener{},
	}

	poller := preconfirmed.NewPoller(
		preConfirmedSource,
		blockchain,
		cfg.broadcasterKind,
		&s.highestBlockHeader,
		s.logger,
		cfg.preConfirmed...,
	)

	// todo(rdr): do something about shared `highestBlockHeader`
	s.preConfirmedPoller = poller

	return s
}

// WithPlugin registers an plugin
func (s *Synchronizer) WithPlugin(plugin junoplugin.JunoPlugin) *Synchronizer {
	s.plugin = plugin
	return s
}

// WithListener registers an EventListener
func (s *Synchronizer) WithListener(listener EventListener) *Synchronizer {
	s.listener = listener
	return s
}

// Run starts the Synchronizer, returns an error if the loop is already running
func (s *Synchronizer) Run(ctx context.Context) error {
	s.syncBlocks(ctx)
	return nil
}

// fetcherTask also returns false when it stops without a block: on cancel or on a reorg.
func (s *Synchronizer) fetcherTask(
	ctx context.Context, height uint64, verifiers *stream.Stream, resetStreams context.CancelFunc,
) (stream.Callback, bool) {
	for {
		select {
		case <-ctx.Done():
			return func() {}, false
		default:
		}

		committedBlock, err := s.dataSource.BlockByNumber(ctx, height)
		if err != nil {
			if lastPossiblyValidHeight, isReorg := s.isReverting(ctx, height); isReorg {
				return func() {
					verifiers.Go(func() stream.Callback {
						return func() {
							s.revertTask(ctx, lastPossiblyValidHeight, resetStreams)
						}
					})
				}, false
			}
			continue
		}

		return func() {
			verifiers.Go(func() stream.Callback {
				return s.verifierTask(ctx, &committedBlock, resetStreams)
			})
		}, true
	}
}

func (s *Synchronizer) isReverting(
	ctx context.Context,
	nextHeight uint64,
) (lastPossiblyValidHeight uint64, isReorg bool) {
	checkTimer := time.Now()

	// If localHeight is somehow not available, we precautionarily assume we're not reverting
	localHeight, err := s.blockchain.Height()
	if err != nil {
		return 0, false
	}

	// Only check if we're waiting for the very next block
	if localHeight+1 != nextHeight {
		s.listener.OnSyncStepDone(OpReorgCheckFast, nextHeight, time.Since(checkTimer))
		return 0, false
	}

	// If unable to fetch remoteHead block, we precautionarily assume we're not reverting
	remoteHead, err := s.dataSource.BlockHeaderLatest(ctx)
	if err != nil {
		s.listener.OnSyncStepDone(OpReorgCheckRemote, nextHeight, time.Since(checkTimer))
		return 0, false
	}
	remoteHeight := remoteHead.Number

	// If a newer block is available, revert will be handled in storeTask
	if remoteHeight > localHeight {
		s.listener.OnSyncStepDone(OpReorgCheckRemote, nextHeight, time.Since(checkTimer))
		return 0, false
	}

	// If the latest block is at the same height as the head, compare their hashes
	// If the latest block is older than the head, compare with the stored block at the same height
	if remoteHeight < localHeight {
		localHeight = remoteHeight
	}

	localHead, err := s.blockchain.BlockHeaderByNumber(localHeight)
	if err != nil {
		return 0, false
	}
	s.listener.OnSyncStepDone(OpReorgCheckLocal, nextHeight, time.Since(checkTimer))

	if *remoteHead.Hash == *localHead.Hash {
		return 0, false
	}

	return remoteHeight - 1, true
}

func (s *Synchronizer) handlePluginRevertBlock() {
	fromBlock, err := s.blockchain.Head()
	if err != nil {
		s.logger.Warn(
			"Failed to retrieve the reverted blockchain head block for the plugin",
			zap.Error(err),
		)
		return
	}
	fromSU, err := s.blockchain.StateUpdateByNumber(fromBlock.Number)
	if err != nil {
		s.logger.Warn("Failed to retrieve the reverted blockchain head state-update for the plugin",
			zap.Error(err),
		)
		return
	}
	reverseStateDiff, err := s.blockchain.GetReverseStateDiff()
	if err != nil {
		s.logger.Warn("Failed to retrieve reverse state diff",
			zap.Uint64("head", fromBlock.Number),
			zap.String("hash", fromBlock.Hash.ShortString()),
			zap.Error(err),
		)
		return
	}

	var toBlockAndStateUpdate *junoplugin.BlockAndStateUpdate
	if fromBlock.Number != 0 {
		toBlock, err := s.blockchain.BlockByHash(fromBlock.ParentHash)
		if err != nil {
			s.logger.Warn("Failed to retrieve the parent block for the plugin", zap.Error(err))
			return
		}
		toSU, err := s.blockchain.StateUpdateByNumber(toBlock.Number)
		if err != nil {
			s.logger.Warn("Failed to retrieve the parents state-update for the plugin", zap.Error(err))
			return
		}
		toBlockAndStateUpdate = &junoplugin.BlockAndStateUpdate{
			Block:       toBlock,
			StateUpdate: toSU,
		}
	}
	err = s.plugin.RevertBlock(
		&junoplugin.BlockAndStateUpdate{Block: fromBlock, StateUpdate: fromSU},
		toBlockAndStateUpdate,
		&reverseStateDiff,
	)
	if err != nil {
		s.logger.Error("Plugin RevertBlock failure:", zap.Error(err))
	}
}

func (s *Synchronizer) verifierTask(
	ctx context.Context,
	committedBlock *CommittedBlock,
	resetStreams context.CancelFunc,
) stream.Callback {
	verifyTimer := time.Now()
	commitments, err := s.blockchain.SanityCheckNewHeight(
		committedBlock.Block,
		committedBlock.StateUpdate,
		committedBlock.NewClasses,
	)
	if err != nil {
		return func() {
			committedBlock.Persisted <- err
			s.logger.Warn(
				"Sanity checks failed",
				zap.Uint64("number", committedBlock.Block.Number),
				zap.String("hash", committedBlock.Block.Hash.ShortString()),
				zap.Error(err),
			)
			resetStreams()
		}
	}

	verified := time.Now()
	s.listener.OnSyncStepDone(OpVerify, committedBlock.Block.Number, verified.Sub(verifyTimer))
	return func() {
		s.listener.OnSyncStepDone(OpVerifyWait, committedBlock.Block.Number, time.Since(verified))
		s.storeTask(ctx, committedBlock, resetStreams, commitments)
	}
}

func (s *Synchronizer) storeTask(
	ctx context.Context,
	committedBlock *CommittedBlock,
	resetStreams context.CancelFunc,
	commitments *core.BlockCommitments,
) {
	select {
	case <-ctx.Done():
		committedBlock.Persisted <- ctx.Err()
		return
	default:
	}

	storeTimer := time.Now()
	block := committedBlock.Block
	stateUpdate := committedBlock.StateUpdate
	newClasses := committedBlock.NewClasses
	eventsBloom := core.EventsBloom(block.Receipts)
	err := s.blockchain.Store(
		block,
		commitments,
		stateUpdate,
		newClasses,
		eventsBloom,
	)
	if err != nil {
		committedBlock.Persisted <- err
		if errors.Is(err, blockchain.ErrParentDoesNotMatchHead) {
			// Block block.Number - 1 is the parent of this block which doesn't match
			// so we need to revert the head to block.Number - 2
			s.revertTask(ctx, block.Number-2, resetStreams)
			return
		}

		s.logger.Warn("Failed storing Block", zap.Uint64("number", block.Number),
			zap.String("hash", block.Hash.ShortString()), zap.Error(err))
		resetStreams()
		return
	}
	committedBlock.Persisted <- nil

	startingBlockNumber := s.startingBlockNumber.Load()
	if startingBlockNumber != nil && block.Number == *startingBlockNumber {
		s.startingBlockHeader.Store(block.Header)
	}

	s.listener.OnSyncStepDone(OpStore, block.Number, time.Since(storeTimer))
	s.listener.OnBlockStored(block.Number, len(block.Transactions))

	highestBlockHeader := s.highestBlockHeader.Load()
	if highestBlockHeader != nil {
		isBehind := highestBlockHeader.Number > block.Number+uint64(maxWorkers())
		if s.catchUpMode != isBehind {
			resetStreams()
			s.catchUpMode = isBehind
		}
	}

	if highestBlockHeader == nil || highestBlockHeader.Number < block.Number {
		s.highestBlockHeader.CompareAndSwap(highestBlockHeader, block.Header)
	}

	if s.currReorg != nil {
		s.reorgPub.Send(s.currReorg)
		s.currReorg = nil // reset the reorg data
	}

	s.newHeadsPub.Send(&core.WithBloom[*core.Block]{Value: block, Bloom: eventsBloom})
	s.logger.Info(
		"Stored Block",
		zap.Uint64("number", block.Number),
		zap.String("hash", block.Hash.ShortString()),
		zap.String("root", block.GlobalStateRoot.ShortString()),
	)
	if s.plugin != nil {
		err := s.plugin.NewBlock(block, stateUpdate, newClasses)
		if err != nil {
			s.logger.Error("Plugin NewBlock failure:", zap.Error(err))
		}
	}

	if s.isPastStopBlock(block.Number + 1) {
		resetStreams() // wakes syncBlocks, which then returns
	}
}

func (s *Synchronizer) revertTask(
	ctx context.Context, lastPossiblyValidHeight uint64, resetStreams context.CancelFunc,
) {
	defer resetStreams()
	shouldContinue := true
	for shouldContinue {
		localHeader, err := s.blockchain.HeadsHeader()
		if err != nil {
			s.logger.Error("Failed to retrieve the local head header", zap.Error(err))
			break
		}

		// Always reorg head newer than lastPossiblyValidHeight. Otherwise, check the hash
		if localHeader.Number <= lastPossiblyValidHeight {
			remoteBlock, err := s.dataSource.BlockByNumber(ctx, localHeader.Number)
			if err != nil {
				s.logger.Error("Failed to retrieve the remote header", zap.Error(err))
				break
			}
			remoteHeader := remoteBlock.Block.Header

			// Double check to avoid reverting the head if the hash is the same
			if *remoteHeader.Hash == *localHeader.Hash {
				break
			}

			// Terminate the loop if the parent hash is the same
			shouldContinue = *remoteHeader.ParentHash != *localHeader.ParentHash
		}

		// Actuallly revert the head and restart the sync process
		if s.plugin != nil {
			s.handlePluginRevertBlock()
		}
		s.revertHead(localHeader)
	}
}

func (s *Synchronizer) nextHeight() uint64 {
	if height, err := s.blockchain.Height(); err == nil {
		return height + 1
	}
	return 0
}

// isPastStopBlock reports whether height is above the block to stop at.
func (s *Synchronizer) isPastStopBlock(height uint64) bool {
	return s.stopAtBlock != 0 && height > s.stopAtBlock
}

func (s *Synchronizer) syncBlocks(syncCtx context.Context) {
	syncCtx, syncCancel := context.WithCancel(syncCtx)
	defer syncCancel()
	defer func() {
		s.startingBlockNumber.Store(nil)
		s.startingBlockHeader.Store(nil)
		s.highestBlockHeader.Store(nil)
	}()

	nextHeight := s.nextHeight()
	startingHeight := nextHeight
	s.startingBlockNumber.Store(&startingHeight)

	if s.readOnlyBlockchain {
		s.pollLatest(syncCtx)
		return
	}

	if s.isPastStopBlock(nextHeight) {
		s.logger.Info("Already at or past the stop block", zap.Uint64("height", nextHeight-1))
		return
	}

	fetchers, verifiers := s.setupWorkers()
	streamCtx, streamCancel := context.WithCancel(syncCtx)

	go s.pollLatest(syncCtx)

	pollPreConfirmedWg := &stdsync.WaitGroup{}
	pollPreConfirmedWg.Go(func() { s.pollPreConfirmedData(streamCtx) })

	for {
		select {
		case <-streamCtx.Done():
			streamCancel()
			fetchers.Wait()
			verifiers.Wait()
			pollPreConfirmedWg.Wait()

			select {
			case <-syncCtx.Done():
				return
			default:
				nextHeight = s.nextHeight()
				if s.isPastStopBlock(nextHeight) {
					s.logger.Info("Reached the stop block", zap.Uint64("height", nextHeight-1))
					return
				}
				streamCtx, streamCancel = context.WithCancel(syncCtx)
				fetchers, verifiers = s.setupWorkers()
				pollPreConfirmedWg.Go(func() { s.pollPreConfirmedData(streamCtx) })
				s.logger.Warn("Restarting sync process",
					zap.Uint64("height", nextHeight),
					zap.Bool("catchUpMode", s.catchUpMode),
				)
			}
		default:
		}

		if s.isPastStopBlock(nextHeight) {
			// Every block up to the stop block is queued: wait until it is stored, or until a
			// failure or reorg restarts the sync from the new height.
			<-streamCtx.Done()
			continue
		}

		curHeight, curStreamCtx, curCancel := nextHeight, streamCtx, streamCancel
		fetchers.Go(func() stream.Callback {
			s.listener.OnFetchStarted()
			fetchTimer := time.Now()
			cb, fetched := s.fetcherTask(curStreamCtx, curHeight, verifiers, curCancel)
			fetchDone := time.Now()
			s.listener.OnFetchDone()
			if !fetched {
				return cb
			}
			s.listener.OnSyncStepDone(OpFetch, curHeight, fetchDone.Sub(fetchTimer))
			return func() {
				s.listener.OnSyncStepDone(OpFetchWait, curHeight, time.Since(fetchDone))
				cb()
			}
		})
		nextHeight++
	}
}

func maxWorkers() int {
	return min(16, runtime.GOMAXPROCS(0))
}

func (s *Synchronizer) setupWorkers() (*stream.Stream, *stream.Stream) {
	numWorkers := 1
	if s.catchUpMode {
		numWorkers = maxWorkers()
	}
	return stream.New().WithMaxGoroutines(numWorkers),
		stream.New().WithMaxGoroutines(runtime.GOMAXPROCS(0))
}

func (s *Synchronizer) revertHead(localHeader *core.Header) {
	s.logger.Info("Reorg detected", zap.String("localHead", localHeader.Hash.String()))
	if err := s.blockchain.RevertHead(); err != nil {
		s.logger.Warn("Failed reverting HEAD",
			zap.String("reverted", localHeader.Hash.String()),
			zap.Error(err),
		)
	} else {
		s.logger.Info("Reverted HEAD", zap.String("reverted", localHeader.Hash.String()))
	}

	if s.currReorg == nil { // first block of the reorg
		s.currReorg = &ReorgBlockRange{
			StartBlockHash: localHeader.Hash,
			StartBlockNum:  localHeader.Number,
			EndBlockHash:   localHeader.Hash,
			EndBlockNum:    localHeader.Number,
		}
	} else { // not the first block of the reorg, adjust the starting block
		s.currReorg.StartBlockHash = localHeader.Hash
		s.currReorg.StartBlockNum = localHeader.Number
	}

	s.listener.OnReorg(localHeader.Number)
}

func (s *Synchronizer) StartingBlockHeader() (*core.Header, error) {
	header := s.startingBlockHeader.Load()
	if header != nil {
		return header, nil
	}

	startingBlockNumber := s.startingBlockNumber.Load()
	if startingBlockNumber == nil {
		return nil, errors.New("starting block number is not set")
	}

	header, err := s.blockchain.BlockHeaderByNumber(*startingBlockNumber)
	if err != nil {
		return nil, fmt.Errorf("getting header for block %d: %w", *startingBlockNumber, err)
	}
	// The sync loop may stop or restart while the fallback DB read is in flight.
	// Only cache the fallback header if it still belongs to the same sync run.
	if s.startingBlockNumber.Load() != startingBlockNumber {
		return nil, errors.New("starting block number changed")
	}
	// Avoid overwriting a full header cached by storeTask while this fallback was reading from DB.
	if !s.startingBlockHeader.CompareAndSwap(nil, header) {
		header = s.startingBlockHeader.Load()
		if header == nil {
			return nil, errors.New("starting block header changed")
		}
	}
	return header, nil
}

func (s *Synchronizer) HighestBlockHeader() *core.Header {
	return s.highestBlockHeader.Load()
}

func (s *Synchronizer) NewHeadsSource() broadcaster.SubscribableSource[*core.WithBloom[*core.Block]] { //nolint:lll // generic type
	return s.newHeadsHub
}

func (s *Synchronizer) ReorgsSource() broadcaster.SubscribableSource[*ReorgBlockRange] {
	return s.reorgHub
}

func (s *Synchronizer) PreConfirmedSource() broadcaster.SubscribableSource[*core.WithBloom[*pending.PreConfirmed]] { //nolint:lll // generic type
	return s.preConfirmedPoller.Source()
}

func (s *Synchronizer) pollLatest(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)

	for {
		header, err := s.dataSource.BlockHeaderLatest(ctx)
		if err != nil {
			s.logger.Warn("Failed fetching latest block", zap.Error(err))
		} else {
			s.highestBlockHeader.Store(header)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Synchronizer) RequestPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return s.preConfirmedPoller.RequestPreConfirmedChain()
}

func (s *Synchronizer) ReadPreConfirmedChain() (preconfirmed.ChainReader, error) {
	return s.preConfirmedPoller.ReadPreConfirmedChain()
}

// note(rdr): shouldn't it be called pollPreconfirmedData?
// pollPreConfirmedData launches the pre_confirmed chain poller.
func (s *Synchronizer) pollPreConfirmedData(ctx context.Context) {
	s.preConfirmedPoller.Run(ctx)
}
