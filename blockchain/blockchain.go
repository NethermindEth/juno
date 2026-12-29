package blockchain

import (
	"errors"
	"fmt"
	"iter"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/blockchain/statebackend"
	"github.com/NethermindEth/juno/broadcaster"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/indexed"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/pruner"
	"github.com/bits-and-blooms/bloom/v3"
)

// l1HeadsCapacity bounds the l1-head hub on the ring backend (KindBroadcast);
// ignored by KindFeed.
const l1HeadsCapacity = 4

// PreConfirmedReader is the subset of the preconfirmed.ChainReader API the
// blockchain's EventFilter needs. Declared here to keep blockchain free of a
// cyclic dependency on the sync/preconfirmed package (the poller already
// imports blockchain).
type PreConfirmedReader interface {
	Length() int
	Head() *pending.PreConfirmed
	OldestFirstWithBloom() iter.Seq[*core.WithBloom[*pending.PreConfirmed]]
}

//go:generate mockgen -destination=../mocks/mock_blockchain.go -package=mocks github.com/NethermindEth/juno/blockchain Reader
type Reader interface {
	Height() (height uint64, err error)

	Head() (head *core.Block, err error)
	L1Head() (core.L1Head, error)
	L1HeadsSource() broadcaster.SubscribableSource[*core.L1Head]
	BlockByNumber(number uint64) (block *core.Block, err error)
	BlockByHash(hash *felt.Felt) (block *core.Block, err error)

	HeadsHeader() (header *core.Header, err error)
	BlockHeaderByNumber(number uint64) (header *core.Header, err error)
	BlockHeaderHashByNumber(number uint64) (blockHash *felt.Felt, err error)
	BlockHeaderByHash(hash *felt.Felt) (header *core.Header, err error)
	BlockTransactionCountByNumber(number uint64) (count uint64, err error)

	BlockNumberByHash(hash *felt.Felt) (uint64, error)
	BlockNumberAndIndexByTxHash(
		hash *felt.TransactionHash,
	) (blockNumber uint64, index uint64, err error)

	TransactionByHash(hash *felt.TransactionHash) (transaction core.Transaction, err error)
	TransactionByBlockNumberAndIndex(
		blockNumber, index uint64,
	) (transaction core.Transaction, err error)
	TransactionsByBlockNumber(blockNumber uint64) (transactions []core.Transaction, err error)
	TransactionsAndReceiptsByBlockNumber(blockNumber uint64) (
		transactions []core.Transaction,
		receipts []*core.TransactionReceipt,
		err error,
	)
	TransactionHashesByBlockNumber(blockNumber uint64) (hashes []felt.TransactionHash, err error)

	Receipt(
		hash *felt.TransactionHash,
	) (receipt *core.TransactionReceipt, blockHash *felt.Felt, blockNumber uint64, err error)
	TransactionAndReceiptByBlockNumberAndIndex(
		blockNumber, index uint64,
	) (
		transaction core.Transaction,
		receipt core.TransactionReceipt,
		blockHash *felt.Felt,
		err error,
	)
	TransactionExecutionStatusByBlockNumberAndIndex(
		blockNumber, index uint64,
	) (status core.TransactionExecutionStatus, err error)

	StateUpdateByNumber(number uint64) (update *core.StateUpdate, err error)
	StateUpdateByHash(hash *felt.Felt) (update *core.StateUpdate, err error)
	L1HandlerTxnHash(msgHash *eth.Hash) (l1HandlerTxnHash felt.TransactionHash, err error)

	HeadState() (core.StateReader, StateCloser, error)
	StateAtBlockHash(blockHash *felt.Felt) (core.StateReader, StateCloser, error)
	StateAtBlockNumber(blockNumber uint64) (core.StateReader, StateCloser, error)
	TrieStateAtBlockNumber(blockNumber uint64) (core.StateReader, StateCloser, error)

	BlockCommitmentsByNumber(blockNumber uint64) (*core.BlockCommitments, error)

	EventFilter(
		addresses []felt.Address,
		keys [][]felt.Felt,
		preConfirmedFn func() (PreConfirmedReader, error),
	) (EventFilterer, error)

	Network() *networks.Network
}

// Re-export statebackend types for API compatibility.
type (
	StateCloser    = statebackend.StateCloser
	SimulateResult = statebackend.SimulateResult
)

var ErrParentDoesNotMatchHead = statebackend.ErrParentDoesNotMatchHead

var _ Reader = (*Blockchain)(nil)

// Blockchain is responsible for keeping track of all things related to the Starknet blockchain
type Blockchain struct {
	network       *networks.Network
	database      db.KeyValueStore
	listener      EventListener
	l1HeadHub     broadcaster.BroadcastHub[*core.L1Head]
	l1HeadPub     broadcaster.Publisher[*core.L1Head]
	cachedFilters *AggregatedBloomFilterCache
	runningFilter *core.RunningEventFilter
	stateBackend  statebackend.StateBackend
}

// options holds configuration for constructing a Blockchain.
type options struct {
	listener                EventListener
	stateVersion            bool
	runningFilterInitialize core.RunningEventFilterInitializer
	retentionFloor          *pruner.RetentionFloor
	broadcasterKind         broadcaster.Kind
}

// Option is a functional option for configuring Blockchain options.
type Option func(*options)

// WithBroadcasterKind selects the backend for the blockchain's event hubs.
// Defaults to broadcaster.KindFeed.
func WithBroadcasterKind(kind broadcaster.Kind) Option {
	return func(o *options) { o.broadcasterKind = kind }
}

// WithListener sets the event listener for the blockchain.
func WithListener(listener EventListener) Option {
	return func(o *options) {
		o.listener = listener
	}
}

// WithNewState enables the new trie2-based state backend when enabled is true.
func WithNewState(enabled bool) Option {
	return func(o *options) { o.stateVersion = enabled }
}

// WithRunningEventFilterInitializer overrides the initializer used to lazily
// bring up the running event filter. Defaults to
// [core.InitializeRunningEventFilter]; pass pruner.InitializeRunningEventFilter
// on pruning nodes.
func WithRunningEventFilterInitializer(initialize core.RunningEventFilterInitializer) Option {
	return func(o *options) {
		o.runningFilterInitialize = initialize
	}
}

// WithRetentionFloor shares a seeded retention floor (see
// [pruner.NewRetentionFloor]) with the state backend, so retention checks
// skip the database. The default unseeded floor probes the database instead.
func WithRetentionFloor(floor *pruner.RetentionFloor) Option {
	return func(o *options) {
		o.retentionFloor = floor
	}
}

func New(database db.KeyValueStore, network *networks.Network, opts ...Option) *Blockchain {
	o := options{
		listener:                &SelectiveListener{},
		stateVersion:            false,
		runningFilterInitialize: core.InitializeRunningEventFilter,
		retentionFloor:          &pruner.RetentionFloor{},
	}
	for _, opt := range opts {
		opt(&o)
	}

	cachedFilters := NewAggregatedBloomCache(AggregatedBloomFilterCacheSize)
	fallback := func(key EventFiltersCacheKey) (core.AggregatedBloomFilterView, error) {
		return core.GetAggregatedBloomFilterView(database, key.fromBlock, key.toBlock)
	}
	cachedFilters.WithFallback(fallback)

	runningFilter := core.NewRunningEventFilterLazy(database, o.runningFilterInitialize)

	l1HeadHub := broadcaster.New[*core.L1Head](
		broadcaster.WithKind(o.broadcasterKind),
		broadcaster.WithCapacity(l1HeadsCapacity),
	)
	l1HeadPub := l1HeadHub.NewPublisher()

	return &Blockchain{
		database:      database,
		network:       network,
		listener:      o.listener,
		l1HeadHub:     l1HeadHub,
		l1HeadPub:     l1HeadPub,
		cachedFilters: cachedFilters,
		runningFilter: runningFilter,
		stateBackend: statebackend.New(
			database,
			runningFilter,
			network,
			o.retentionFloor,
			o.stateVersion,
		),
	}
}

func (b *Blockchain) Network() *networks.Network {
	return b.network
}

// Height returns the latest block height. If blockchain is empty nil is returned.
func (b *Blockchain) Height() (uint64, error) {
	b.listener.OnRead("Height")
	return core.ChainHeightBucket.Get(b.database, struct{}{})
}

func (b *Blockchain) Head() (*core.Block, error) {
	b.listener.OnRead("Head")
	curHeight, err := core.ChainHeightBucket.Get(b.database, struct{}{})
	if err != nil {
		return nil, err
	}

	return core.GetBlockByNumber(b.database, curHeight)
}

func (b *Blockchain) HeadsHeader() (*core.Header, error) {
	b.listener.OnRead("HeadsHeader")
	height, err := core.ChainHeightBucket.Get(b.database, struct{}{})
	if err != nil {
		return nil, err
	}

	header, err := core.BlockHeadersByNumberBucket.Get(b.database, height)
	if err != nil {
		return nil, err
	}

	return &header, nil
}

func (b *Blockchain) BlockByNumber(number uint64) (*core.Block, error) {
	b.listener.OnRead("BlockByNumber")
	return core.GetBlockByNumber(b.database, number)
}

func (b *Blockchain) BlockHeaderByNumber(number uint64) (*core.Header, error) {
	b.listener.OnRead("BlockHeaderByNumber")
	header, err := core.BlockHeadersByNumberBucket.Get(b.database, number)
	if err != nil {
		return nil, err
	}

	return &header, nil
}

func (b *Blockchain) BlockTransactionCountByNumber(number uint64) (uint64, error) {
	b.listener.OnRead("BlockTransactionCountByNumber")
	return core.GetBlockTransactionCountByNumber(b.database, number)
}

func (b *Blockchain) BlockHeaderHashByNumber(number uint64) (*felt.Felt, error) {
	b.listener.OnRead("BlockHeaderHashByNumber")
	return core.GetBlockHeaderHashByNumber(b.database, number)
}

func (b *Blockchain) GlobalStateRootByBlockNumber(number uint64) (*felt.StateRootHash, error) {
	b.listener.OnRead("GlobalStateRootByBlockNumber")
	return core.GetGlobalStateRootByBlockNumber(b.database, number)
}

func (b *Blockchain) BlockNumberByHash(hash *felt.Felt) (uint64, error) {
	b.listener.OnRead("BlockNumberByHash")
	return core.BlockHeaderNumbersByHashBucket.Get(b.database, hash)
}

func (b *Blockchain) BlockByHash(hash *felt.Felt) (*core.Block, error) {
	b.listener.OnRead("BlockByHash")
	blockNum, err := core.BlockHeaderNumbersByHashBucket.Get(b.database, hash)
	if err != nil {
		return nil, err
	}

	return core.GetBlockByNumber(b.database, blockNum)
}

func (b *Blockchain) BlockHeaderByHash(hash *felt.Felt) (*core.Header, error) {
	b.listener.OnRead("BlockHeaderByHash")
	return core.GetBlockHeaderByHash(b.database, hash)
}

func (b *Blockchain) StateUpdateByNumber(number uint64) (*core.StateUpdate, error) {
	b.listener.OnRead("StateUpdateByNumber")
	stateUpdate, err := core.StateUpdatesByBlockNumberBucket.Get(b.database, number)
	if err != nil {
		return nil, err
	}

	return &stateUpdate, nil
}

func (b *Blockchain) StateUpdateByHash(hash *felt.Felt) (*core.StateUpdate, error) {
	b.listener.OnRead("StateUpdateByHash")
	return core.GetStateUpdateByHash(b.database, hash)
}

func (b *Blockchain) L1HandlerTxnHash(msgHash *eth.Hash) (felt.TransactionHash, error) {
	b.listener.OnRead("L1HandlerTxnHash")
	return core.GetL1HandlerTxnHashByMsgHash(b.database, msgHash.Bytes())
}

// TransactionByBlockNumberAndIndex returns db.ErrKeyNotFound if the block's transaction
// data is missing and indexed.ErrIndexOutOfBounds if the index is outside that data.
func (b *Blockchain) TransactionByBlockNumberAndIndex(blockNumber, index uint64) (core.Transaction, error) {
	b.listener.OnRead("TransactionByBlockNumberAndIndex")
	return core.GetTransactionByBlockAndIndex(b.database, blockNumber, index)
}

// TransactionByHash gets the transaction for a given hash.
func (b *Blockchain) TransactionByHash(hash *felt.TransactionHash) (core.Transaction, error) {
	b.listener.OnRead("TransactionByHash")
	return core.GetTransactionByHash(b.database, hash)
}

// TransactionsByBlockNumber gets all transactions for a given block number
func (b *Blockchain) TransactionsByBlockNumber(number uint64) ([]core.Transaction, error) {
	b.listener.OnRead("TransactionsByBlockNumber")
	return core.GetTransactionsByBlockNumber(b.database, number)
}

// TransactionsAndReceiptsByBlockNumber gets all transactions and receipts for a given block number
func (b *Blockchain) TransactionsAndReceiptsByBlockNumber(
	number uint64,
) ([]core.Transaction, []*core.TransactionReceipt, error) {
	b.listener.OnRead("TransactionsAndReceiptsByBlockNumber")
	return core.GetTransactionsAndReceiptsByBlockNumber(b.database, number)
}

// BlockNumberAndIndexByTxHash gets transaction block number and index by Tx hash
func (b *Blockchain) BlockNumberAndIndexByTxHash(
	hash *felt.TransactionHash,
) (blockNumber, txIndex uint64, returnedErr error) {
	b.listener.OnRead("BlockNumberAndIndexByTxHash")
	data, err := core.TransactionBlockNumbersAndIndicesByHashBucket.Get(b.database, hash)
	return data.Number, data.Index, err
}

// Receipt gets the transaction receipt for a given transaction hash.
// TODO: Return TransactionReceipt instead of *TransactionReceipt.
func (b *Blockchain) Receipt(
	hash *felt.TransactionHash,
) (*core.TransactionReceipt, *felt.Felt, uint64, error) {
	b.listener.OnRead("Receipt")
	bnIndex, err := core.TransactionBlockNumbersAndIndicesByHashBucket.Get(b.database, hash)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("locating transaction %v: %w", hash, err)
	}

	receipt, err := core.GetReceiptByBlockAndIndex(
		b.database,
		bnIndex.Number,
		bnIndex.Index,
	)
	if errors.Is(err, indexed.ErrIndexOutOfBounds) {
		err = db.ErrKeyNotFound
	}
	if err != nil {
		return nil, nil, 0, fmt.Errorf(
			"reading receipt at block number %d and index %d: %w",
			bnIndex.Number, bnIndex.Index, err,
		)
	}

	blockHash, err := core.GetBlockHeaderHashByNumber(b.database, bnIndex.Number)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("reading hash of block %d: %w", bnIndex.Number, err)
	}

	return receipt, blockHash, bnIndex.Number, nil
}

// TransactionAndReceiptByBlockNumberAndIndex returns a transaction, its receipt and the hash of
// the block holding them.
func (b *Blockchain) TransactionAndReceiptByBlockNumberAndIndex(
	blockNumber, index uint64,
) (core.Transaction, core.TransactionReceipt, *felt.Felt, error) {
	b.listener.OnRead("TransactionAndReceiptByBlockNumberAndIndex")

	transaction, receipt, err := core.GetTransactionAndReceiptByBlockAndIndex(
		b.database, blockNumber, index,
	)
	if err != nil {
		return nil, core.TransactionReceipt{}, nil, fmt.Errorf(
			"reading transaction and receipt at block number %d and index %d: %w",
			blockNumber, index, err,
		)
	}

	blockHash, err := core.GetBlockHeaderHashByNumber(b.database, blockNumber)
	if err != nil {
		return nil, core.TransactionReceipt{}, nil, fmt.Errorf(
			"reading hash of block %d: %w", blockNumber, err,
		)
	}

	return transaction, *receipt, blockHash, nil
}

// TransactionHashesByBlockNumber returns the transaction hashes of a given block.
func (b *Blockchain) TransactionHashesByBlockNumber(number uint64) ([]felt.TransactionHash, error) {
	b.listener.OnRead("TransactionHashesByBlockNumber")
	return core.GetTransactionHashesByBlockNumber(b.database, number)
}

// TransactionExecutionStatusByBlockNumberAndIndex returns only the status subset of a receipt.
func (b *Blockchain) TransactionExecutionStatusByBlockNumberAndIndex(
	blockNumber, index uint64,
) (core.TransactionExecutionStatus, error) {
	b.listener.OnRead("TransactionExecutionStatusByBlockNumberAndIndex")
	return core.GetTransactionExecutionStatusByBlockAndIndex(b.database, blockNumber, index)
}

func (b *Blockchain) L1HeadsSource() broadcaster.SubscribableSource[*core.L1Head] {
	return b.l1HeadHub
}

func (b *Blockchain) L1Head() (core.L1Head, error) {
	b.listener.OnRead("L1Head")
	return core.L1HeightBucket.Get(b.database, struct{}{})
}

func (b *Blockchain) SetL1Head(update *core.L1Head) error {
	b.l1HeadPub.Send(update)
	return core.L1HeightBucket.Put(b.database, struct{}{}, update)
}

// Store takes a block and state update and performs sanity checks before putting in the database.
func (b *Blockchain) Store(
	block *core.Block,
	blockCommitments *core.BlockCommitments,
	stateUpdate *core.StateUpdate,
	newClasses map[felt.ClassHash]core.ClassDefinition,
	eventsBloom *bloom.BloomFilter,
) error {
	return b.stateBackend.Store(
		block,
		blockCommitments,
		stateUpdate,
		newClasses,
		eventsBloom,
	)
}

func (b *Blockchain) BlockCommitmentsByNumber(blockNumber uint64) (*core.BlockCommitments, error) {
	b.listener.OnRead("BlockCommitmentsByNumber")
	commitments, err := core.BlockCommitmentsBucket.Get(b.database, blockNumber)
	if err != nil {
		return nil, err
	}

	return &commitments, nil
}

// SanityCheckNewHeight checks integrity of a block and resulting state update
func (b *Blockchain) SanityCheckNewHeight(block *core.Block, stateUpdate *core.StateUpdate,
	newClasses map[felt.ClassHash]core.ClassDefinition,
) (*core.BlockCommitments, error) {
	if !block.Hash.Equal(stateUpdate.BlockHash) {
		return nil, errors.New("block hashes do not match")
	}
	if !block.GlobalStateRoot.Equal(stateUpdate.NewRoot) {
		return nil, errors.New("block's GlobalStateRoot does not match state update's NewRoot")
	}

	if err := core.VerifyClassHashes(newClasses); err != nil {
		return nil, err
	}

	return b.stateBackend.VerifyBlockHash(block, stateUpdate.StateDiff)
}

// HeadState returns a StateReader that provides a stable view to the latest state
func (b *Blockchain) HeadState() (core.StateReader, StateCloser, error) {
	b.listener.OnRead("HeadState")
	return b.stateBackend.HeadState()
}

// StateAtBlockNumber returns a StateReader that provides
// a stable view to the state at the given block number
func (b *Blockchain) StateAtBlockNumber(
	blockNumber uint64,
) (core.StateReader, StateCloser, error) {
	b.listener.OnRead("StateAtBlockNumber")
	return b.stateBackend.StateAtBlockNumber(blockNumber)
}

// StateAtBlockHash returns a StateReader that provides
// a stable view to the state at the given block hash
func (b *Blockchain) StateAtBlockHash(
	// todo: this should be *felt.Hash or *felt.BlockHash
	blockHash *felt.Felt,
) (core.StateReader, StateCloser, error) {
	b.listener.OnRead("StateAtBlockHash")
	return b.stateBackend.StateAtBlockHash(blockHash)
}

// TrieStateAtBlockNumber returns a StateReader with trie access at the given block number.
func (b *Blockchain) TrieStateAtBlockNumber(
	blockNumber uint64,
) (core.StateReader, StateCloser, error) {
	b.listener.OnRead("TrieStateAtBlockNumber")
	return b.stateBackend.TrieStateAtBlockNumber(blockNumber)
}

// EventFilter returns an EventFilter object that is tied to a snapshot of the blockchain
func (b *Blockchain) EventFilter(
	addresses []felt.Address,
	keys [][]felt.Felt,
	preConfirmedFn func() (PreConfirmedReader, error),
) (EventFilterer, error) {
	b.listener.OnRead("EventFilter")
	latest, err := core.ChainHeightBucket.Get(b.database, struct{}{})
	if err != nil {
		return nil, err
	}

	return newEventFilter(
		b.database,
		addresses,
		keys,
		0,
		latest,
		preConfirmedFn,
		b.cachedFilters,
		b.runningFilter,
	), nil
}

// RevertHead reverts the head block
func (b *Blockchain) RevertHead() error {
	if err := b.stateBackend.RevertHead(); err != nil {
		return err
	}
	b.cachedFilters.Reset()
	return nil
}

func (b *Blockchain) GetReverseStateDiff() (core.StateDiff, error) {
	return b.stateBackend.GetReverseStateDiff()
}

// Simulate returns what the new completed header and state update would be if the
// provided block was added to the chain.
func (b *Blockchain) Simulate(
	block *core.Block,
	stateUpdate *core.StateUpdate,
	newClasses map[felt.ClassHash]core.ClassDefinition,
	sign core.BlockSignFunc,
) (SimulateResult, error) {
	return b.stateBackend.Simulate(block, stateUpdate, newClasses, sign)
}

// Finalise checks the block correctness and appends it to the chain
func (b *Blockchain) Finalise(
	block *core.Block,
	stateUpdate *core.StateUpdate,
	newClasses map[felt.ClassHash]core.ClassDefinition,
	sign core.BlockSignFunc,
	eventsBloom *bloom.BloomFilter,
) error {
	return b.stateBackend.Finalise(block, stateUpdate, newClasses, sign, eventsBloom)
}

func (b *Blockchain) StoreGenesis(
	diff *core.StateDiff,
	classes map[felt.ClassHash]core.ClassDefinition,
) error {
	receipts := make([]*core.TransactionReceipt, 0)

	block := &core.Block{
		Header: &core.Header{
			ParentHash:       new(felt.Zero[felt.Felt]()),
			Number:           0,
			SequencerAddress: new(felt.Zero[felt.Address]()),
			L1GasPriceETH:    new(felt.Zero[felt.Felt]()),
			L1GasPriceSTRK:   new(felt.Zero[felt.Felt]()),
		},
		Transactions: make([]core.Transaction, 0),
		Receipts:     receipts,
	}
	stateUpdate := &core.StateUpdate{
		OldRoot:   new(felt.Zero[felt.StateRootHash]()),
		StateDiff: diff,
	}
	newClasses := classes

	return b.Finalise(block, stateUpdate, newClasses, nil, core.EventsBloom(receipts))
}

func (b *Blockchain) WriteRunningEventFilter() error {
	return b.runningFilter.Write()
}
