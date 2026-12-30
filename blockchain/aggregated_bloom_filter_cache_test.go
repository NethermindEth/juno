package blockchain_test

import (
	"encoding/binary"
	"errors"
	"math/rand"
	"testing"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/bits-and-blooms/bloom/v3"
	"github.com/stretchr/testify/require"
)

// randomEventKeys generates a random 2D slice of felts to simulate event log keys.
// keysPerEvent sets "topic count"; subKeysPerKey is for composite keys (set to 1 for regular).
func randomEventKeys(t *testing.T, keysPerEvent, subKeysPerKey int) [][]felt.Felt {
	t.Helper()
	keys := make([][]felt.Felt, keysPerEvent)
	for i := range keys {
		keys[i] = make([]felt.Felt, subKeysPerKey)
		for j := range keys[i] {
			key := felt.NewRandom[felt.Felt]()
			keys[i][j] = *key
		}
	}
	return keys
}

// EventTestCase describes an event/contract with its block mappings for assertions.
type eventTestCase struct {
	contractAddress felt.Address
	keys            [][]felt.Felt
	expectedBlocks  []uint64 // Populated by the insert routine
}

// GenerateRandomEvents creates n random events (addresses+keys) for use in filters.
func generateRandomEvents(t *testing.T, n, keysPerEvent, subKeysPerKey int) []*eventTestCase {
	t.Helper()
	events := make([]*eventTestCase, n)
	for i := range n {
		addr := felt.Random[felt.Address]()
		keys := randomEventKeys(t, keysPerEvent, subKeysPerKey)
		events[i] = &eventTestCase{
			contractAddress: addr,
			keys:            keys,
			expectedBlocks:  []uint64{},
		}
	}
	return events
}

// PopulateAggregatedBloomFilters generates AggregatedBloomFilters for a block segment,
// fills them with random events, and tracks which events went in which block.
func populateAggregatedBloomFilters(
	t *testing.T,
	numAggregatedFilters uint64,
	events []*eventTestCase,
	blocksPerFilter uint64,
) []*core.AggregatedBloomFilter {
	t.Helper()
	filterSet := make([]*core.AggregatedBloomFilter, numAggregatedFilters)
	fromBlock := uint64(0)
	for i := range numAggregatedFilters {
		filter := core.NewAggregatedFilter(fromBlock)
		for j := range blocksPerFilter {
			blockNumber := fromBlock + j
			bloomInst := bloom.New(core.EventsBloomLength, core.EventsBloomHashFuncs)
			insertedEvents := make(map[int]struct{})
			// For this test, random events in each block
			numEvents := 1 + rand.Intn(3)
			for range numEvents {
				eventIdx := rand.Intn(len(events))
				if _, already := insertedEvents[eventIdx]; already {
					continue // avoid double-inserting same event in this block
				}
				insertedEvents[eventIdx] = struct{}{}
				ev := events[eventIdx]
				bloomInst.Add(ev.contractAddress.Marshal())
				// Insert all keys for the event
				for index, keySet := range ev.keys {
					for _, key := range keySet {
						keyBytes := key.Bytes()
						keyAndIndexBytes := binary.AppendVarint(keyBytes[:], int64(index))
						bloomInst.Add(keyAndIndexBytes)
					}
				}
				// track for assertion
				events[eventIdx].expectedBlocks = append(events[eventIdx].expectedBlocks, blockNumber)
			}
			require.NoError(t, filter.Insert(bloomInst, blockNumber))
		}
		filterSet[i] = &filter
		fromBlock += blocksPerFilter
	}
	return filterSet
}

// PopulateAggregatedBloomFilters generates AggregatedBloomFilters for a block segment,
// fills them deterministically by emitted given event every nth block
func populateAggregatedBloomDeterministic(
	t *testing.T,
	numAggregatedFilters uint64,
	test *eventTestCase,
	blocksPerFilter uint64,
	emmittedEvery uint64,
) []*core.AggregatedBloomFilter {
	t.Helper()
	// Setup aggregated bloom filters per block range

	filters := make([]*core.AggregatedBloomFilter, numAggregatedFilters)
	fromBlock := uint64(0)

	for i := range numAggregatedFilters {
		filter := core.NewAggregatedFilter(fromBlock)

		for j := range blocksPerFilter {
			blockNumber := fromBlock + j

			// only emit this event once per 4 block
			if blockNumber%emmittedEvery != 0 {
				continue
			}
			innerBloom := bloom.New(core.EventsBloomLength, core.EventsBloomHashFuncs)

			innerBloom.Add(test.contractAddress.Marshal())
			// Flatten keys from all positions in event filter keys
			for index, keySet := range test.keys {
				for _, key := range keySet {
					keyBytes := key.Bytes()
					keyAndIndexBytes := binary.AppendVarint(keyBytes[:], int64(index))
					innerBloom.Add(keyAndIndexBytes)
				}
			}
			test.expectedBlocks = append(test.expectedBlocks, blockNumber)

			require.NoError(t, filter.Insert(innerBloom, blockNumber))
		}
		// Insert keys belonging to event filters that map to this block
		filters[i] = &filter
		fromBlock += core.NumBlocksPerFilter
	}

	return filters
}

// filtersToViews marshals decoded filters into the raw-blob views the cache stores.
func filtersToViews(
	t *testing.T,
	filters []*core.AggregatedBloomFilter,
) []*core.AggregatedBloomFilterView {
	t.Helper()
	views := make([]*core.AggregatedBloomFilterView, len(filters))
	for i, filter := range filters {
		blob, err := filter.MarshalBinary()
		require.NoError(t, err)
		var view core.AggregatedBloomFilterView
		require.NoError(t, view.UnmarshalBinary(blob))
		views[i] = &view
	}
	return views
}

func TestMatchBlockIterator_InsertAndQueryRandomEvents(t *testing.T) {
	numEvents := 64
	numAggregatedBloomFilters := uint64(16)
	blocksPerFilter := core.NumBlocksPerFilter
	chainHeight := numAggregatedBloomFilters*blocksPerFilter - 1

	// Generate 'numEvents' random event definitions
	events := generateRandomEvents(t, numEvents, 3, 1) // 3 topics per event, no subkeys

	// Build windowed filters and populate with random event emissions
	filters := populateAggregatedBloomFilters(t, numAggregatedBloomFilters, events, blocksPerFilter)

	testDB := memory.New()
	// Create cache and insert filters
	cache := blockchain.NewAggregatedBloomCache(int(numAggregatedBloomFilters))
	cache.SetMany(filtersToViews(t, filters))
	runningFilterStart := numAggregatedBloomFilters * blocksPerFilter
	innerFilter := core.NewAggregatedFilter(runningFilterStart)
	runningFilter := core.NewRunningEventFilterHot(testDB, &innerFilter, runningFilterStart)
	for _, test := range events {
		// Create iterator for event
		contractAddresses := []felt.Address{test.contractAddress}
		matcher := blockchain.NewEventMatcher(contractAddresses, test.keys)

		iterator, err := cache.NewMatchedBlockIterator(0, chainHeight, 0, &matcher, runningFilter)
		require.NoError(t, err)

		/// checks found blocks in range match expected ones
		for _, expectedBlock := range test.expectedBlocks {
			blockNumber, ok, err := iterator.Next()
			require.NoError(t, err)
			require.True(t, ok, "Iterator exhausted earlier than expected")
			require.Equal(t, expectedBlock, blockNumber)
		}

		blockNumber, ok, err := iterator.Next()
		require.NoError(t, err)
		require.Equal(t, uint64(0), blockNumber)
		require.False(t, ok)
	}
}

func TestMatchedBlockIterator_BasicCases(t *testing.T) {
	var numAggregatedBloomFilters uint64 = 16
	chainHeight := numAggregatedBloomFilters*core.NumBlocksPerFilter - 1

	events := generateRandomEvents(t, 1, 3, 1)
	test := events[0]
	emmitedEvery := 4
	filters := populateAggregatedBloomDeterministic(t, numAggregatedBloomFilters, test, core.NumBlocksPerFilter, uint64(emmitedEvery))

	cache := blockchain.NewAggregatedBloomCache(int(numAggregatedBloomFilters))
	cache.SetMany(filtersToViews(t, filters))

	testDB := memory.New()
	var maxScannedLimit uint64 = 0
	contractAddresses := []felt.Address{test.contractAddress}
	eventMatcher := blockchain.NewEventMatcher(contractAddresses, test.keys)
	innerFilter := core.NewAggregatedFilter(chainHeight + 1)
	runningFilter := core.NewRunningEventFilterHot(testDB, &innerFilter, chainHeight+1)
	t.Run("returns only what is in range", func(t *testing.T) {
		var start, end, blockRange uint64 = 0, core.NumBlocksPerFilter * numAggregatedBloomFilters, core.NumBlocksPerFilter / 4

		for start < end {
			currRangeEnd := min(start+blockRange-1, numAggregatedBloomFilters*core.NumBlocksPerFilter-1)

			// Create filter for event
			iterator, err := cache.NewMatchedBlockIterator(
				start,
				currRangeEnd,
				maxScannedLimit,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)

			// Round to next multiple of 4 or keep as is if already multiple of 4
			nextExpected := ((start + 3) / 4) * 4
			for nextExpected <= currRangeEnd {
				blockNumber, ok, err := iterator.Next()
				require.True(t, ok, "Iterator exhausted earlier than expected")
				require.NoError(t, err)
				require.Equal(t, nextExpected, blockNumber)
				nextExpected += 4
			}

			blockNumber, ok, err := iterator.Next()
			require.NoError(t, err)
			require.Equal(t, uint64(0), blockNumber)
			require.False(t, ok)
			start += blockRange
		}
	})
	t.Run("maxScanned stops early", func(t *testing.T) {
		maxScannedLimit = uint64(10_000)
		// Create filter for event
		iterator, err := cache.NewMatchedBlockIterator(0, chainHeight, maxScannedLimit, &eventMatcher, runningFilter)
		require.NoError(t, err)

		// for 10_000 blocks scan we need
		for range maxScannedLimit {
			_, ok, err := iterator.Next()
			require.NoError(t, err)
			require.True(t, ok, "iterator exhausted earlier than expected")
		}
		_, ok, err := iterator.Next()
		require.False(t, ok, "iterator not exhausted once exceeded max scan")
		require.ErrorIs(t, err, blockchain.ErrMaxScannedBlockLimitExceed)
	})

	t.Run("range with no matches", func(t *testing.T) {
		// Create filter for event
		iterator, err := cache.NewMatchedBlockIterator(1, 3, maxScannedLimit, &eventMatcher, runningFilter)
		require.NoError(t, err)

		_, ok, err := iterator.Next()
		require.False(t, ok)
		require.NoError(t, err)
	})

	t.Run("fromBlock > toBlock should create exhausted iterator", func(t *testing.T) {
		// FromBlock must lte to toBlock
		iter, err := cache.NewMatchedBlockIterator(2, 1, maxScannedLimit, &eventMatcher, runningFilter)
		require.NoError(t, err)
		blockNum, ok, err := iter.Next()
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, uint64(0), blockNum)
	})

	t.Run("range falls into running filter", func(t *testing.T) {
		currBlockFilter := bloom.New(core.EventsBloomLength, core.EventsBloomHashFuncs)
		currBlockFilter.Add(test.contractAddress.Marshal())

		// Insert all keys for the event
		for index, keySet := range test.keys {
			for _, key := range keySet {
				keyBytes := key.Bytes()
				keyAndIndexBytes := binary.AppendVarint(keyBytes[:], int64(index))
				currBlockFilter.Add(keyAndIndexBytes)
			}
		}
		runningFrom, err := runningFilter.FromBlock()
		require.NoError(t, err)
		require.NoError(t, runningFilter.Insert(currBlockFilter, runningFrom))

		iterator, err := cache.NewMatchedBlockIterator(
			runningFrom,
			runningFrom,
			maxScannedLimit,
			&eventMatcher,
			runningFilter,
		)
		require.NoError(t, err)

		matchedBlock, ok, err := iterator.Next()
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, runningFrom, matchedBlock)
	})

	t.Run("range with cache misses", func(t *testing.T) {
		views := filtersToViews(t, filters)

		t.Run("fallback fetch", func(t *testing.T) {
			// Cache capacity of 2 forces evictions and fallback calls across 16 filters.
			smallCache := blockchain.NewAggregatedBloomCache(2)
			fallbackCalls := 0
			smallCache.WithFallback(
				func(key blockchain.EventFiltersCacheKey) (core.AggregatedBloomFilterView, error) {
					view := views[fallbackCalls%len(views)]
					fallbackCalls++
					return *view, nil
				},
			)
			iterator, err := smallCache.NewMatchedBlockIterator(
				0,
				chainHeight,
				0,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)

			for expected := uint64(0); expected <= chainHeight; expected += uint64(emmitedEvery) {
				blockNumber, ok, err := iterator.Next()
				require.NoError(t, err)
				require.True(t, ok, "iterator exhausted earlier than expected")
				require.Equal(t, expected, blockNumber)
			}

			blockNumber, ok, err := iterator.Next()
			require.NoError(t, err)
			require.False(t, ok)
			require.Equal(t, uint64(0), blockNumber)
			require.Equal(t, int(numAggregatedBloomFilters), fallbackCalls)

			// Re-Scanning the last window must hit the cache .
			lastView := views[len(views)-1]
			lastIter, err := smallCache.NewMatchedBlockIterator(
				lastView.FromBlock(),
				lastView.ToBlock(),
				0,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)
			_, _, err = lastIter.Next()
			require.NoError(t, err)
			require.Equal(t, int(numAggregatedBloomFilters), fallbackCalls)

			// Re-scanning the first window must miss (evicted) and call the fallback again
			firstView := views[0]
			firstIter, err := smallCache.NewMatchedBlockIterator(
				firstView.FromBlock(),
				firstView.ToBlock(),
				0,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)
			_, _, err = firstIter.Next()
			require.NoError(t, err)
			require.Equal(t, int(numAggregatedBloomFilters)+1, fallbackCalls)
		})

		t.Run("fallback error", func(t *testing.T) {
			expectedErr := errors.New("db read failed")
			errCache := blockchain.NewAggregatedBloomCache(2)
			errCache.WithFallback(
				func(key blockchain.EventFiltersCacheKey) (core.AggregatedBloomFilterView, error) {
					return core.AggregatedBloomFilterView{}, expectedErr
				},
			)
			iterErr, err := errCache.NewMatchedBlockIterator(
				0,
				chainHeight,
				0,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)
			_, ok, err := iterErr.Next()
			require.False(t, ok)
			require.ErrorIs(t, err, expectedErr)
		})

		t.Run("bounds mismatch", func(t *testing.T) {
			mismatchCache := blockchain.NewAggregatedBloomCache(2)
			mismatchCache.WithFallback(
				func(key blockchain.EventFiltersCacheKey) (core.AggregatedBloomFilterView, error) {
					return *views[0], nil
				},
			)
			iterMismatch, err := mismatchCache.NewMatchedBlockIterator(
				core.NumBlocksPerFilter,
				chainHeight,
				0,
				&eventMatcher,
				runningFilter,
			)
			require.NoError(t, err)
			_, ok, err := iterMismatch.Next()
			require.False(t, ok)
			require.ErrorIs(t, err, blockchain.ErrFetchedFilterBoundsMismatch)
		})
	})
}

func TestMatchedBlockIterator_MatchAllSkipsBloomLookups(t *testing.T) {
	// Empty cache and nil fallback: any bloom lookup would fail with
	// ErrAggregatedBloomFilterFallbackNil, so a full iteration proves the
	// match-all fast path never touches bloom data.
	cache := blockchain.NewAggregatedBloomCache(1)

	testDB := memory.New()
	runningFilterStart := 10 * core.NumBlocksPerFilter
	innerFilter := core.NewAggregatedFilter(runningFilterStart)
	runningFilter := core.NewRunningEventFilterHot(testDB, &innerFilter, runningFilterStart)

	matchAllMatchers := map[string]blockchain.EventMatcher{
		"no addresses, no keys":       blockchain.NewEventMatcher(nil, nil),
		"empty key positions only":    blockchain.NewEventMatcher(nil, [][]felt.Felt{{}, {}}),
		"empty addresses, empty keys": blockchain.NewEventMatcher([]felt.Address{}, [][]felt.Felt{}),
	}
	const start, end = 5, core.NumBlocksPerFilter + 10 // spans two windows
	for name, matcher := range matchAllMatchers {
		t.Run(name, func(t *testing.T) {
			iterator, err := cache.NewMatchedBlockIterator(start, end, 0, &matcher, runningFilter)
			require.NoError(t, err)

			for expected := uint64(start); expected <= end; expected++ {
				blockNumber, ok, err := iterator.Next()
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, expected, blockNumber)
			}
			_, ok, err := iterator.Next()
			require.NoError(t, err)
			require.False(t, ok)
		})
	}

	t.Run("addressed matcher still needs bloom data", func(t *testing.T) {
		matcher := blockchain.NewEventMatcher([]felt.Address{felt.Random[felt.Address]()}, nil)
		iterator, err := cache.NewMatchedBlockIterator(start, end, 0, &matcher, runningFilter)
		require.NoError(t, err)

		_, _, err = iterator.Next()
		require.ErrorIs(t, err, blockchain.ErrAggregatedBloomFilterFallbackNil)
	})

	t.Run("non-empty key at later position still needs bloom data", func(t *testing.T) {
		matcher := blockchain.NewEventMatcher(nil, [][]felt.Felt{{}, {felt.Random[felt.Felt]()}})
		iterator, err := cache.NewMatchedBlockIterator(start, end, 0, &matcher, runningFilter)
		require.NoError(t, err)

		_, _, err = iterator.Next()
		require.ErrorIs(t, err, blockchain.ErrAggregatedBloomFilterFallbackNil)
	})
}

// A block is inserted into the running filter before the batch that stores it is committed. When
// that block completes a window, readers must still find the events of the blocks before it.
func TestMatchedBlockIterator_WindowCompletedBeforeCommit(t *testing.T) {
	database := memory.New()
	filter := core.NewAggregatedFilter(0)
	runningFilter := core.NewRunningEventFilterHot(database, &filter, 0)

	addr := felt.Random[felt.Address]()
	windowEnd := core.NumBlocksPerFilter - 1
	eventBlock := windowEnd - 1
	for blockNumber := range windowEnd {
		blockBloom := bloom.New(core.EventsBloomLength, core.EventsBloomHashFuncs)
		if blockNumber == eventBlock {
			addrBytes := addr.Bytes()
			blockBloom.Add(addrBytes[:])
		}
		require.NoError(t, runningFilter.Insert(blockBloom, blockNumber))
	}

	cache := blockchain.NewAggregatedBloomCache(1)
	cache.WithFallback(
		func(blockchain.EventFiltersCacheKey) (core.AggregatedBloomFilterView, error) {
			return core.GetAggregatedBloomFilterView(database, 0, windowEnd)
		},
	)
	matcher := blockchain.NewEventMatcher([]felt.Address{addr}, nil)
	requireEventFound := func() {
		t.Helper()
		it, err := cache.NewMatchedBlockIterator(
			eventBlock, eventBlock, 0, &matcher, runningFilter,
		)
		require.NoError(t, err)
		blockNumber, ok, err := it.Next()
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, eventBlock, blockNumber)
	}
	requireEventFound()

	batch := database.NewBatch()
	emptyBloom := bloom.New(core.EventsBloomLength, core.EventsBloomHashFuncs)
	require.NoError(t, runningFilter.InsertWithBatch(batch, emptyBloom, windowEnd))
	requireEventFound()

	require.NoError(t, batch.Write())
	requireEventFound()
}
