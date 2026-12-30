package core

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/NethermindEth/juno/db"
	"github.com/bits-and-blooms/bitset"
	"github.com/bits-and-blooms/bloom/v3"
)

// RunningEventFilterInitializer brings a lazy RunningEventFilter to a working
// state on first access.
type RunningEventFilterInitializer func(db.KeyValueStore) (*RunningEventFilter, error)

// RunningEventFilter provides a thread-safe wrapper around AggregatedBloomFilter
// that automatically manages the creation of new filters when the current one
// reaches its capacity. It maintains the current state of event filtering across
// the blockchain.
type RunningEventFilter struct {
	inner *AggregatedBloomFilter // The current aggregated filter
	next  uint64                 // The next block number to process
	// The last completed window. A block is inserted before its batch is committed, so readers
	// may need this window before they can find it in the database.
	lastCompleted *AggregatedBloomFilter
	mu            sync.RWMutex
	database      db.KeyValueStore

	initialize RunningEventFilterInitializer
	initErr    error
	lazyOnce   sync.Once
}

func (f *RunningEventFilter) ensureInit() error {
	if f.initialize != nil {
		f.lazyOnce.Do(func() {
			filter, err := f.initialize(f.database)
			if err != nil {
				f.initErr = fmt.Errorf("couldn't initialize the running event filter: %w", err)
				return
			}
			f.inner = filter.inner
			f.next = filter.next
		})
	}
	return f.initErr
}

// NewRunningEventFilterHot returns a RunningEventFilter that wraps the provided
// aggregated filter with the expected next block to process.
func NewRunningEventFilterHot(
	database db.KeyValueStore,
	filter *AggregatedBloomFilter,
	nextBlock uint64,
) *RunningEventFilter {
	return &RunningEventFilter{
		database: database,
		inner:    filter,
		next:     nextBlock,
	}
}

// NewRunningEventFilterLazy returns a RunningEventFilter whose state is
// initialized on first access via the supplied initializer.
func NewRunningEventFilterLazy(
	database db.KeyValueStore,
	initialize RunningEventFilterInitializer,
) *RunningEventFilter {
	return &RunningEventFilter{database: database, initialize: initialize}
}

// Insert adds a bloom filter for a single block, updating the internal
// aggregated filter. If the current window is full, it will be persisted using
// AggregatedBloomFiltersBucket and a new window will be started.
// This implementation assumes blocks are not missed.
// Returns an error if the block cannot be inserted.
func (f *RunningEventFilter) Insert(
	bloom *bloom.BloomFilter,
	blockNumber uint64,
) error {
	return f.insert(f.database, bloom, blockNumber)
}

// InsertWithBatch is like [RunningEventFilter.Insert] but routes the
// window-rollover persistence through the supplied batch.
func (f *RunningEventFilter) InsertWithBatch(
	batch db.Batch,
	bloom *bloom.BloomFilter,
	blockNumber uint64,
) error {
	return f.insert(batch, bloom, blockNumber)
}

func (f *RunningEventFilter) insert(
	writer db.KeyValueWriter,
	bloom *bloom.BloomFilter,
	blockNumber uint64,
) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.ensureInit(); err != nil {
		return err
	}

	if err := f.inner.Insert(bloom, blockNumber); err != nil {
		return fmt.Errorf(
			"inserting block %d into window [%d,%d]: %w",
			blockNumber, f.inner.FromBlock(), f.inner.ToBlock(), err,
		)
	}

	if blockNumber == f.inner.ToBlock() {
		if err := AggregatedBloomFiltersBucket.Put(writer, f.inner.RangeKey(), f.inner); err != nil {
			return fmt.Errorf(
				"persisting aggregated filter for window [%d,%d]: %w",
				f.inner.FromBlock(), f.inner.ToBlock(), err,
			)
		}
		filter := NewAggregatedFilter(blockNumber + 1)
		f.lastCompleted = f.inner
		f.inner = &filter
	}

	f.next = blockNumber + 1
	return nil
}

// BlocksForKeys returns a bitset indicating which blocks within the range might contain
// the given keys. If no keys are provided, returns a bitset with all bits set.
func (f *RunningEventFilter) BlocksForKeys(keys [][]byte) (*bitset.BitSet, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return nil, err
	}

	return f.inner.BlocksForKeys(keys), nil
}

// BlocksForKeysInto reuses a preallocated bitset (should be NumBlocksPerFilter bits).
func (f *RunningEventFilter) BlocksForKeysInto(keys [][]byte, out *bitset.BitSet) error {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return err
	}

	return f.inner.BlocksForKeysInto(keys, out)
}

// FromBlock returns the starting block number of the current filter window.
func (f *RunningEventFilter) FromBlock() (uint64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return 0, err
	}

	return f.inner.fromBlock, nil
}

// ToBlock returns the ending block number of the current filter window.
func (f *RunningEventFilter) ToBlock() (uint64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return 0, err
	}

	return f.inner.toBlock, nil
}

// NextBlock returns the next block number to be processed.
func (f *RunningEventFilter) NextBlock() (uint64, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return 0, err
	}

	return f.next, nil
}

// Clone returns a deep copy of the RunningEventFilter—including a full copy of its
// internal AggregatedBloomFilter window.
func (f *RunningEventFilter) Clone() (*RunningEventFilter, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return nil, err
	}

	innerCopy := f.inner.Clone()
	return NewRunningEventFilterHot(f.database, &innerCopy, f.next), nil
}

// InnerFilter returns the current AggregatedBloomFilter window.
// The returned pointer aliases internal state; mutations are visible to f.
// Use [RunningEventFilter.Clone] for an independent copy.
func (f *RunningEventFilter) InnerFilter() (*AggregatedBloomFilter, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return nil, err
	}

	return f.inner, nil
}

// WindowFilter returns the filter of the window starting at fromBlock if it is the current or the
// last completed one, and nil otherwise. In that case the filter has to be read from the database.
// The returned pointer aliases internal state and must not be modified.
func (f *RunningEventFilter) WindowFilter(fromBlock uint64) (*AggregatedBloomFilter, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()

	if err := f.ensureInit(); err != nil {
		return nil, err
	}

	if f.inner.FromBlock() == fromBlock {
		return f.inner, nil
	}
	if f.lastCompleted != nil && f.lastCompleted.FromBlock() == fromBlock {
		return f.lastCompleted, nil
	}
	return nil, nil
}

// OnReorg reverts the last processed block from the running filter. Writes
// the persisted-filter deletion on backward boundary cross directly to
// f.database; use [RunningEventFilter.OnReorgWithBatch] to commit it
// atomically with the caller's revert batch.
func (f *RunningEventFilter) OnReorg() error {
	return f.onReorg(f.database)
}

// OnReorgWithBatch is like [RunningEventFilter.OnReorg] but routes the
// stale-filter deletion through the supplied batch, so it commits or
// rolls back atomically with the caller's chain-state revert.
func (f *RunningEventFilter) OnReorgWithBatch(batch db.Batch) error {
	return f.onReorg(batch)
}

func (f *RunningEventFilter) onReorg(writer db.KeyValueWriter) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.ensureInit(); err != nil {
		return err
	}

	currRangeStart := f.inner.FromBlock()
	curBlock := f.next - 1
	// Falls into previous filter's range
	if curBlock == currRangeStart-1 {
		// Drop the persisted filter; in-memory clears are about to be discarded
		// on swap and a future rollover will repopulate this window.
		if err := AggregatedBloomFiltersBucket.Delete(writer, f.inner.RangeKey()); err != nil {
			return fmt.Errorf(
				"deleting stale persisted filter for window [%d,%d]: %w",
				f.inner.FromBlock(), f.inner.ToBlock(), err,
			)
		}

		rangeStartAligned := curBlock - (curBlock % NumBlocksPerFilter)
		rangeEndAligned := rangeStartAligned + MaxBlockOffsetPerFilter

		lastStoredFilter, err := AggregatedBloomFiltersBucket.Get(
			f.database,
			db.AggregatedBloomFilterRangeKey{FromBlock: rangeStartAligned, ToBlock: rangeEndAligned},
		)
		if err != nil {
			return err
		}
		f.inner = &lastStoredFilter
		f.lastCompleted = nil
	}

	f.next = curBlock
	return f.inner.clear(curBlock)
}

// Write writes the current state of the RunningEventFilter to persistent storage.
func (f *RunningEventFilter) Write() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if err := f.ensureInit(); err != nil {
		return err
	}

	return WriteRunningEventFilter(f.database, f)
}

// InitializeRunningEventFilter is the default initializer for nodes that do
// not prune. It assumes every block below the chain head is fully retained;
// the rebuild walks back to genesis if needed and errors out when a header is
// missing. For pruning nodes, use [pruner.InitializeRunningEventFilter] instead.
func InitializeRunningEventFilter(database db.KeyValueStore) (*RunningEventFilter, error) {
	latest, err := ChainHeightBucket.Get(database, struct{}{})
	if err != nil {
		if errors.Is(err, db.ErrKeyNotFound) {
			filter := NewAggregatedFilter(0)
			return NewRunningEventFilterHot(database, &filter, 0), nil
		}
		return nil, fmt.Errorf("getting chain height: %w", err)
	}

	stored, err := GetRunningEventFilter(database)
	if err != nil && !errors.Is(err, db.ErrKeyNotFound) {
		return nil, fmt.Errorf("getting stored running event filter: %w", err)
	}
	if err == nil {
		next, err := stored.NextBlock()
		if err != nil {
			return nil, fmt.Errorf("reading stored next block: %w", err)
		}
		inner, err := stored.InnerFilter()
		if err != nil {
			return nil, fmt.Errorf("reading stored inner filter: %w", err)
		}
		// Caught up — return the snapshot as-is.
		if next == latest+1 {
			return NewRunningEventFilterHot(database, inner, next), nil
		}
		// Same-window gap — resume the snapshot and fill in place.
		if next <= latest && latest <= inner.ToBlock() {
			rf := NewRunningEventFilterHot(database, inner, next)
			if fillErr := fillRunningEventFilter(database, rf, next, latest); fillErr != nil {
				return nil, fmt.Errorf(
					"filling running event filter [%d, %d]: %w",
					next, latest, fillErr,
				)
			}
			return rf, nil
		}
	}

	// Multi-window gap, future-dated snapshot, or no snapshot — rebuild.
	rf, err := rebuildRunningEventFilter(database, latest)
	if err != nil {
		return nil, fmt.Errorf("rebuilding running event filter up to %d: %w", latest, err)
	}
	return rf, nil
}

// fillRunningEventFilter walks [from, latest] and Inserts each block's
// event bloom filter into rf, reconstructing the bloom from the block's
// receipts. Errors if any block's receipts in the range are missing.
func fillRunningEventFilter(
	database db.KeyValueStore,
	rf *RunningEventFilter,
	from,
	latest uint64,
) error {
	for blockNum := from; blockNum <= latest; blockNum++ {
		receipts, err := GetReceiptsByBlockNumber(database, blockNum)
		if err != nil {
			return fmt.Errorf("getting receipts by block number %d: %w", blockNum, err)
		}
		if err := rf.Insert(EventsBloom(receipts), blockNum); err != nil {
			return fmt.Errorf("inserting block %d in events bloom: %w", blockNum, err)
		}
	}
	return nil
}

// rebuildRunningEventFilter walks back from latest to find the most recent
// persisted aggregated filter, then fills forward to latest by inserting each
// block's bloom. Used by [InitializeRunningEventFilter] on non-pruning nodes —
// every header in the fill range is expected to be present.
func rebuildRunningEventFilter(
	database db.KeyValueStore,
	latest uint64,
) (*RunningEventFilter, error) {
	rangeStartAligned := latest - latest%NumBlocksPerFilter
	lastStoredFilterRangeEnd := rangeStartAligned + MaxBlockOffsetPerFilter

	var continueFrom uint64
	for {
		_, err := AggregatedBloomFiltersBucket.Get(
			database,
			db.AggregatedBloomFilterRangeKey{
				FromBlock: rangeStartAligned,
				ToBlock:   lastStoredFilterRangeEnd,
			},
		)
		if err == nil {
			continueFrom = lastStoredFilterRangeEnd + 1
			break
		}
		if !errors.Is(err, db.ErrKeyNotFound) {
			return nil, fmt.Errorf(
				"scanning for aggregated bloom filter at range [%d, %d]: %w",
				rangeStartAligned, lastStoredFilterRangeEnd, err)
		}
		if rangeStartAligned == 0 {
			break
		}
		rangeStartAligned -= NumBlocksPerFilter
		lastStoredFilterRangeEnd -= NumBlocksPerFilter
	}

	filter := NewAggregatedFilter(continueFrom)
	runningFilter := NewRunningEventFilterHot(database, &filter, continueFrom)
	if err := fillRunningEventFilter(database, runningFilter, continueFrom, latest); err != nil {
		return nil, fmt.Errorf(
			"filling running event filter [%d, %d]: %w",
			continueFrom, latest, err,
		)
	}
	return runningFilter, nil
}

func (f *RunningEventFilter) MarshalBinary() ([]byte, error) {
	var buf bytes.Buffer

	// Marshal the AggregatedBloomFilter (inner)
	innerBytes, err := f.inner.MarshalBinary()
	if err != nil {
		return nil, fmt.Errorf("marshal AggregatedBloomFilter: %w", err)
	}

	if err := binary.Write(&buf, binary.BigEndian, uint32(len(innerBytes))); err != nil {
		return nil, fmt.Errorf("write inner filter length: %w", err)
	}
	if _, err := buf.Write(innerBytes); err != nil {
		return nil, fmt.Errorf("write inner filter bytes: %w", err)
	}

	if err := binary.Write(&buf, binary.BigEndian, f.next); err != nil {
		return nil, fmt.Errorf("write next block: %w", err)
	}

	return buf.Bytes(), nil
}

func (f *RunningEventFilter) UnmarshalBinary(data []byte) error {
	r := bytes.NewReader(data)

	var innerLen uint32
	if err := binary.Read(r, binary.BigEndian, &innerLen); err != nil {
		return fmt.Errorf("read inner filter length: %w", err)
	}
	innerBytes := make([]byte, innerLen)
	if _, err := io.ReadFull(r, innerBytes); err != nil {
		return fmt.Errorf("read inner filter bytes: %w", err)
	}

	f.inner = &AggregatedBloomFilter{}
	if err := f.inner.UnmarshalBinary(innerBytes); err != nil {
		return fmt.Errorf("unmarshal AggregatedBloomFilter: %w", err)
	}

	if err := binary.Read(r, binary.BigEndian, &f.next); err != nil {
		return fmt.Errorf("read next block: %w", err)
	}

	f.initErr = nil
	f.mu = sync.RWMutex{}
	f.lazyOnce = sync.Once{}
	f.initialize = nil

	return nil
}
