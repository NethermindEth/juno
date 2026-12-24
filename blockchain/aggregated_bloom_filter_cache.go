package blockchain

import (
	"errors"
	"fmt"
	"sync"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/utils/lru"
	"github.com/bits-and-blooms/bitset"
)

// NOTE(Ege): consider making it configurable
const AggregatedBloomFilterCacheSize = 16

// Provides cache-accelerated lookup of blockchain events
// across block ranges by aggregating bloom filters. It includes LRU-cached filters
// and efficient block iterators for event queries.

// EventFiltersCacheKey uniquely identifies a range of blocks whose aggregated bloom
// filter is cached. Used as the lookup key for bloom filter caches.
type EventFiltersCacheKey struct {
	fromBlock uint64
	toBlock   uint64
}

// AggregatedBloomFilterCache stores and manages LRU-cached aggregated bloom
// filter views for block ranges, supporting fallback loading and bulk insertion.
// It is safe for concurrent use.
type AggregatedBloomFilterCache struct {
	mu           sync.RWMutex
	gen          uint64
	cache        *lru.Cache[EventFiltersCacheKey, *core.AggregatedBloomFilterView]
	fallbackFunc func(EventFiltersCacheKey) (core.AggregatedBloomFilterView, error)
}

// NewAggregatedBloomCache creates a new LRU cache for aggregated bloom filter
// views with the specified maximum size (number of ranges to cache).
func NewAggregatedBloomCache(size int) *AggregatedBloomFilterCache {
	return &AggregatedBloomFilterCache{
		cache: lru.New[
			EventFiltersCacheKey,
			*core.AggregatedBloomFilterView,
		](size),
	}
}

// WithFallback sets a fallback fetch function to be used if a requested
// filter view is not found in the cache. The provided function must
// return a view matching the queried range, or an error.
func (c *AggregatedBloomFilterCache) WithFallback(
	fallback func(EventFiltersCacheKey) (core.AggregatedBloomFilterView, error),
) {
	c.fallbackFunc = fallback
}

// Reset clears the entire bloom filter cache, removing all stored filters.
func (c *AggregatedBloomFilterCache) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.cache.Purge()
}

// SetMany inserts multiple aggregated bloom filter views into the cache.
// Each view is keyed by its block range.
func (c *AggregatedBloomFilterCache) SetMany(views []*core.AggregatedBloomFilterView) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, view := range views {
		c.cache.Add(
			EventFiltersCacheKey{
				fromBlock: view.FromBlock(),
				toBlock:   view.ToBlock(),
			},
			view,
		)
	}
}

// MatchedBlockIterator iterates over candidate block numbers within a block range
// that may match an event query, using cached (or fetched) aggregated bloom filters
// for efficient windowed scanning and filtering.
type MatchedBlockIterator struct {
	currentBits        *bitset.BitSet // current candidate blocks bitset to iterate
	nextIndex          uint64         // next bit index to test and possibly yield
	rangeStart         uint64         // starting block number of the filter range
	currentWindowStart uint64         // absolute block start of currently loaded window
	rangeEnd           uint64         // end block number of the filter range
	done               bool           // iteration finished flag

	maxScanned   uint64 // max number of blocks to iterate (0 = unlimited)
	scannedCount uint64 // number of blocks yielded so far

	cache         *AggregatedBloomFilterCache
	runningFilter *core.RunningEventFilter
	matcher       *EventMatcher
}

var (
	ErrMaxScannedBlockLimitExceed       = errors.New("max scanned blocks exceeded")
	ErrAggregatedBloomFilterFallbackNil = errors.New("aggregated bloom filter does not have fallback")
	ErrFetchedFilterBoundsMismatch      = errors.New("fetched filter bounds mismatch")
	ErrNilRunningFilter                 = errors.New("running filter is nil")
)

// NewMatchedBlockIterator constructs an iterator for block numbers within [fromBlock, toBlock]
// that may match the given EventMatcher. The scan can be limited to maxScanned candidate
// blocks. It uses cached (or fetched via fallback) AggregatedBloomFilter windows for
// efficiency.
// Returns an error if input is invalid or required state is missing.
func (c *AggregatedBloomFilterCache) NewMatchedBlockIterator(
	fromBlock, toBlock uint64,
	maxScanned uint64,
	matcher *EventMatcher,
	runningFilter *core.RunningEventFilter,
) (MatchedBlockIterator, error) {
	if runningFilter == nil {
		return MatchedBlockIterator{}, ErrNilRunningFilter
	}

	windowStart := fromBlock - (fromBlock % core.NumBlocksPerFilter)
	return MatchedBlockIterator{
		rangeStart:         fromBlock,
		rangeEnd:           toBlock,
		maxScanned:         maxScanned,
		cache:              c,
		runningFilter:      runningFilter,
		matcher:            matcher,
		currentWindowStart: windowStart,
		// If from_block > to_block return exhausted iterator
		done: fromBlock > toBlock,
	}, nil
}

// loadNextWindow prepares the iterator to scan the next window of blocks,
// loading or fetching the corresponding AggregatedBloomFilter as necessary.
// Advances currentBits and nextIndex appropriately for iteration.
// Returns an error if the cache or fallback retrieval fails, or if a filter's block range is inconsistent.
func (it *MatchedBlockIterator) loadNextWindow() error {
	if it.done {
		return nil
	}

	// Calculate next window start aligned to block range
	var windowStart uint64
	if it.currentBits == nil {
		it.currentBits = bitset.New(uint(core.NumBlocksPerFilter))
		windowStart = it.currentWindowStart
		it.nextIndex = it.rangeStart % core.NumBlocksPerFilter // offset for first window
	} else {
		windowStart = it.currentWindowStart + core.NumBlocksPerFilter
		it.nextIndex = 0 // offset 0 for subsequent windows
	}

	if windowStart > it.rangeEnd {
		it.done = true
		return nil
	}

	fromAligned := windowStart - (windowStart % core.NumBlocksPerFilter)
	toAligned := fromAligned + core.NumBlocksPerFilter - 1

	if err := it.fillCurrentBits(fromAligned, toAligned); err != nil {
		return err
	}
	it.currentWindowStart = fromAligned // set current window start absolute index
	return nil
}

// fillCurrentBits computes the candidate-block bits for the aligned window into currentBits,
// sourcing the filter from the running filter, the cache, or the fallback.
func (it *MatchedBlockIterator) fillCurrentBits(fromAligned, toAligned uint64) error {
	// A matcher with no addresses and no keys matches every block, so skip the
	// bloom lookup entirely instead of fetching a filter to compute all-ones.
	if it.matcher.matchesAllBlocks() {
		it.currentBits.SetAll()
		return nil
	}

	// Falls into range of running filter
	runningFrom, err := it.runningFilter.FromBlock()
	if err != nil {
		return fmt.Errorf("reading running filter from-block: %w", err)
	}
	if fromAligned == runningFrom {
		inner, err := it.runningFilter.InnerFilter()
		if err != nil {
			return fmt.Errorf("reading running filter inner filter: %w", err)
		}
		err = it.matcher.getCandidateBlocksForFilterInto(inner, it.currentBits)
		if err != nil {
			return fmt.Errorf("getting candidate blocks for running filter: %w", err)
		}
		return nil
	}

	key := EventFiltersCacheKey{fromBlock: fromAligned, toBlock: toAligned}
	filter, ok := it.cache.cache.Get(key)

	if ok {
		err := it.matcher.getCandidateBlocksForFilterInto(filter, it.currentBits)
		if err != nil {
			return fmt.Errorf("getting candidate blocks for cached filter: %w", err)
		}
		return nil
	}

	// Not found in cache and not fall into range of running filter
	if it.cache.fallbackFunc == nil {
		return ErrAggregatedBloomFilterFallbackNil
	}

	it.cache.mu.RLock()
	gen := it.cache.gen
	it.cache.mu.RUnlock()

	fetched, err := it.cache.fallbackFunc(key)
	if err != nil {
		return fmt.Errorf("fetching aggregated bloom filter via fallback: %w", err)
	}
	filter = &fetched
	if filter.FromBlock() != fromAligned || filter.ToBlock() != toAligned {
		return ErrFetchedFilterBoundsMismatch
	}

	it.cache.mu.Lock()
	if it.cache.gen == gen {
		it.cache.cache.Add(EventFiltersCacheKey{fromBlock: filter.FromBlock(), toBlock: filter.ToBlock()}, filter)
	}
	it.cache.mu.Unlock()

	err = it.matcher.getCandidateBlocksForFilterInto(filter, it.currentBits)
	if err != nil {
		return fmt.Errorf("getting candidate blocks for fetched filter: %w", err)
	}
	return nil
}

// Next advances the iterator to the next matching block number within the scanned range.
// Returns the next candidate block number (absolute), a boolean indicating if such exists,
// and any error encountered (including scan limit exhaustion or fallback fetch errors).
// When ok == false and error is nil, the iteration is complete.
func (it *MatchedBlockIterator) Next() (uint64, bool, error) {
	if it.done {
		return 0, false, nil
	}

	/// Load the first filter
	if it.currentBits == nil {
		if err := it.loadNextWindow(); err != nil {
			it.done = true
			return 0, false, err
		}
		if it.done {
			return 0, false, nil
		}
	}

	// Search till finding next set bit or iterator exhausts
	next, found := it.currentBits.NextSet(uint(it.nextIndex))
	for !found {
		if err := it.loadNextWindow(); err != nil {
			it.done = true
			return 0, false, err
		}

		if it.done {
			return 0, false, nil
		}
		next, found = it.currentBits.NextSet(uint(it.nextIndex))
	}

	// Calculate absolute block number relative to current window
	blockNum := it.currentWindowStart + uint64(next)
	if blockNum > it.rangeEnd {
		it.done = true
		return 0, false, nil
	}
	it.nextIndex = uint64(next) + 1

	if it.maxScanned > 0 {
		it.scannedCount++
		if it.scannedCount > it.maxScanned {
			it.done = true
			return blockNum, false, ErrMaxScannedBlockLimitExceed
		}
	}

	return blockNum, true, nil
}
