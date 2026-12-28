package pruner_test

import (
	"context"
	"testing"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/pruner"
	"github.com/NethermindEth/juno/pruner/testutils"
	_ "github.com/NethermindEth/juno/utils/cbor/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testTargetBatchByteSize = 96 * db.Megabyte

var layouts = []testutils.Layout{testutils.DeprecatedLayout, testutils.NewStateLayout}

// storeBlocks stores blocks [from, to) with history in the given layout.
func storeBlocks(
	t *testing.T,
	from, to uint64,
	layout testutils.Layout,
) (db.KeyValueStore, []*testutils.StoredBlock) {
	t.Helper()
	database := testutils.NewPebbleTestDB(t)
	blocks := make([]*testutils.StoredBlock, to)
	for i := from; i < to; i++ {
		blocks[i] = testutils.StoreBlockWithLayout(t, database, i, 0, layout)
	}
	return database, blocks
}

// TestPruneUpto verifies the complete prune lifecycle with realistic block
// counts: what survives, what gets deleted, and the two intentional
// carve-outs (BlockHashLag headers and the single hash→number mapping at
// endExclusive-1).
//
// Setup: 30 blocks (0..29). BlockHashLag = 10. Call PruneUpto(20).
//
// Expected after the call:
//
//	Blocks [0, 10):  fully pruned (below the lag floor).
//	Blocks [10, 20): commitments / state updates / txs / tx-hash lookups /
//	                 state history pruned. Headers KEPT (lag carve-out).
//	                 Hash→number mapping KEPT only for block 19; pruned
//	                 for blocks 10..18.
//	Blocks [20, 30): untouched.
func TestPruneUpto(t *testing.T) {
	const totalBlocks uint64 = 30
	const endExclusive uint64 = 20
	lag := core.BlockHashLag
	require.GreaterOrEqual(t, endExclusive, lag)

	for _, layout := range layouts {
		t.Run(layout.String(), func(t *testing.T) {
			database, blocks := storeBlocks(t, 0, totalBlocks, layout)
			want := testutils.HistoryAnswers(t, database, blocks, endExclusive-1, totalBlocks-1)

			pruned, oldestKept, err := pruner.PruneUpto(
				t.Context(),
				database,
				endExclusive,
				testTargetBatchByteSize,
			)
			require.NoError(t, err)
			assert.Equal(t, endExclusive, pruned)
			assert.Equal(t, endExclusive, oldestKept)

			testutils.AssertPostPruneState(t, database, blocks, endExclusive, lag)
			assert.Equal(t, want,
				testutils.HistoryAnswers(t, database, blocks, endExclusive-1, totalBlocks-1))
		})
	}
}

func TestPruneUpto_NoOp(t *testing.T) {
	t.Run("empty database returns 0", func(t *testing.T) {
		database := testutils.NewPebbleTestDB(t)
		pruned, oldestKept, err := pruner.PruneUpto(t.Context(), database, 20, testTargetBatchByteSize)
		require.NoError(t, err)
		assert.Zero(t, pruned)
		assert.Zero(t, oldestKept)
	})

	cases := []struct {
		name           string
		chainStart     uint64
		endExclusive   uint64
		wantOldestKept uint64
	}{
		{"endExclusive at oldestKept", 5, 5, 5},
		{"endExclusive below oldestKept", 10, 5, 10},
	}
	for _, layout := range layouts {
		for _, tc := range cases {
			t.Run(layout.String()+"/"+tc.name+" is a no-op", func(t *testing.T) {
				database, blocks := storeBlocks(t, tc.chainStart, 30, layout)
				pruned, oldestKept, err := pruner.PruneUpto(
					t.Context(),
					database,
					tc.endExclusive,
					testTargetBatchByteSize,
				)
				require.NoError(t, err)
				assert.Zero(t, pruned)
				assert.Equal(t, tc.wantOldestKept, oldestKept)
				for i := tc.chainStart; i < 30; i++ {
					testutils.AssertBlockExists(t, database, blocks[i])
				}
			})
		}
	}
}

// cancelAfterGets wraps a KeyValueStore and cancels the supplied context
// after the n-th Get call. pruneHashKeyedUpto issues exactly one Get per
// loop iteration (core.StateUpdatesByBlockNumberBucket.Get), so this lets a test
// stop the sweep at a precise block boundary.
type cancelAfterGets struct {
	db.KeyValueStore
	cancel context.CancelFunc
	after  int
	count  int
}

func (c *cancelAfterGets) Get(key []byte, cb func([]byte) error) error {
	c.count++
	if c.count == c.after {
		c.cancel()
	}
	return c.KeyValueStore.Get(key, cb)
}

// TestPruneUpto_ResumeAfterMidwayCancel verifies that cancelling PruneUpto
// after some blocks have been processed and re-running picks up exactly
// where the first call stopped — no block is processed twice, none is
// skipped. Asserted by summing the per-call blocksPruned counts.
func TestPruneUpto_ResumeAfterMidwayCancel(t *testing.T) {
	const totalBlocks uint64 = 30
	const endExclusive uint64 = 25
	const cancelAfter = 10 // cancel after the 10th state-update Get

	for _, layout := range layouts {
		t.Run(layout.String(), func(t *testing.T) {
			database, blocks := storeBlocks(t, 0, totalBlocks, layout)
			want := testutils.HistoryAnswers(t, database, blocks, endExclusive-1, totalBlocks-1)

			ctx, cancel := context.WithCancel(t.Context())
			wrapped := &cancelAfterGets{KeyValueStore: database, cancel: cancel, after: cancelAfter}

			pruned1, oldestKept1, err := pruner.PruneUpto(
				ctx, wrapped, endExclusive, testTargetBatchByteSize,
			)
			require.NoError(t, err)
			require.Greater(t, pruned1, uint64(0), "first call should make progress before cancel")
			require.Less(t, pruned1, endExclusive, "first call must not finish the full window")
			assert.Equal(t, pruned1, oldestKept1,
				"oldestKept after partial prune == pruned (start was 0)")

			pruned2, oldestKept2, err := pruner.PruneUpto(
				t.Context(), database, endExclusive, testTargetBatchByteSize,
			)
			require.NoError(t, err)
			assert.Equal(t, endExclusive, oldestKept2)

			assert.Equal(t, endExclusive, pruned1+pruned2,
				"sum of blocks pruned across both calls must equal the full window — "+
					"any duplicate or skipped block would break this invariant")

			// End-state: blocks below the lag floor are gone, blocks ≥ endExclusive intact.
			for i := range endExclusive - core.BlockHashLag {
				testutils.AssertBlockPruned(t, database, blocks[i])
			}
			testutils.AssertStateHistoryPruned(t, database, blocks[:endExclusive])
			for i := endExclusive; i < totalBlocks; i++ {
				testutils.AssertBlockExists(t, database, blocks[i])
			}
			assert.Equal(t, want,
				testutils.HistoryAnswers(t, database, blocks, endExclusive-1, totalBlocks-1))
		})
	}
}

// TestPruneUpto_RollingCarveOut verifies that across two consecutive
// PruneUpto calls, the hash→number carve-out rolls forward correctly:
// after each call exactly one extra mapping survives below oldestKept,
// and the previous extra is cleaned up by the next call's start-1 sweep.
func TestPruneUpto_RollingCarveOut(t *testing.T) {
	const totalBlocks uint64 = 40
	lag := core.BlockHashLag

	for _, layout := range layouts {
		t.Run(layout.String(), func(t *testing.T) {
			database, blocks := storeBlocks(t, 0, totalBlocks, layout)
			want := testutils.HistoryAnswers(t, database, blocks, 29, totalBlocks-1)

			// Call 1: prune up to 20.
			pruned, oldestKept, err := pruner.PruneUpto(t.Context(), database, 20, testTargetBatchByteSize)
			require.NoError(t, err)
			assert.Equal(t, uint64(20), pruned)
			assert.Equal(t, uint64(20), oldestKept)
			testutils.AssertPostPruneState(t, database, blocks, 20, lag)

			// Call 2: prune up to 30. OldestRetainedBlock returns 20 now, so we prune 10 more.
			pruned, oldestKept, err = pruner.PruneUpto(t.Context(), database, 30, testTargetBatchByteSize)
			require.NoError(t, err)
			assert.Equal(t, uint64(10), pruned)
			assert.Equal(t, uint64(30), oldestKept)
			testutils.AssertPostPruneState(t, database, blocks, 30, lag)
			assert.Equal(t, want, testutils.HistoryAnswers(t, database, blocks, 29, totalBlocks-1))
		})
	}
}

// TestPruneUpto_CarveOutPreservedOnCancel verifies that cancelling PruneUpto
// either before the loop starts or mid-loop never deletes the hash→number
// carve-out at oldestKept-1.
func TestPruneUpto_CarveOutPreservedOnCancel(t *testing.T) {
	const totalBlocks uint64 = 40
	lag := core.BlockHashLag

	t.Run("already cancelled context", func(t *testing.T) {
		for _, layout := range layouts {
			t.Run(layout.String(), func(t *testing.T) {
				database, blocks := storeBlocks(t, 0, totalBlocks, layout)

				// Initial prune to 20 establishes carve-out at block 19.
				pruned, oldestKept, err := pruner.PruneUpto(
					t.Context(), database, 20, testTargetBatchByteSize,
				)
				require.NoError(t, err)
				require.Equal(t, uint64(20), pruned)
				require.Equal(t, uint64(20), oldestKept)

				// Call PruneUpto with an already-cancelled context.
				ctx, cancel := context.WithCancel(t.Context())
				cancel()

				pruned, oldestKept, err = pruner.PruneUpto(
					ctx, database, 30, testTargetBatchByteSize,
				)
				require.NoError(t, err)
				assert.Equal(t, uint64(0), pruned)
				assert.Equal(t, uint64(20), oldestKept)
				testutils.AssertPostPruneState(t, database, blocks, 20, lag)
			})
		}
	})

	t.Run("mid-loop cancel", func(t *testing.T) {
		for _, layout := range layouts {
			t.Run(layout.String(), func(t *testing.T) {
				database, blocks := storeBlocks(t, 0, totalBlocks, layout)

				// Initial prune to 20 establishes carve-out at block 19.
				pruned, oldestKept, err := pruner.PruneUpto(
					t.Context(), database, 20, testTargetBatchByteSize,
				)
				require.NoError(t, err)
				require.Equal(t, uint64(20), pruned)
				require.Equal(t, uint64(20), oldestKept)

				// Prune to 30, cancelling mid-loop.
				ctx, cancel := context.WithCancel(t.Context())
				wrapped := &cancelAfterGets{KeyValueStore: database, cancel: cancel, after: 5}

				pruned, oldestKept, err = pruner.PruneUpto(
					ctx, wrapped, 30, testTargetBatchByteSize,
				)
				require.NoError(t, err)
				require.Greater(t, pruned, uint64(0))
				require.Less(t, oldestKept, uint64(30))
				testutils.AssertPostPruneState(t, database, blocks, oldestKept, lag)
			})
		}
	})
}

// TestPruneBlockDataUpto exercises the range-tombstone half on its own,
// confirming the BlockHashLag carve-out for headers without the per-block
// hash-keyed work that PruneUpto wraps around it.
func TestPruneBlockDataUpto(t *testing.T) {
	const totalBlocks uint64 = 30
	const endExclusive uint64 = 20
	lag := core.BlockHashLag

	database := testutils.NewPebbleTestDB(t)
	for i := range totalBlocks {
		testutils.StoreBlock(t, database, i)
	}

	testutils.WithBatch(t, database, func(batch db.Batch) error {
		return pruner.PruneBlockDataUpto(batch, endExclusive)
	})

	// Headers below the lag floor: gone.
	for i := range endExclusive - lag {
		assert.False(t, testutils.BlockHeaderExists(database, i),
			"header at block %d should be deleted", i)
	}
	// Headers in the lag window: kept.
	for i := endExclusive - lag; i < endExclusive; i++ {
		assert.True(t, testutils.BlockHeaderExists(database, i),
			"header at block %d should be kept (lag carve-out)", i)
	}
	// Headers beyond endExclusive: untouched.
	for i := endExclusive; i < totalBlocks; i++ {
		assert.True(t, testutils.BlockHeaderExists(database, i),
			"header at block %d should be untouched", i)
	}

	// Number-keyed buckets without a lag: deleted across the full window.
	for i := range endExclusive {
		assert.False(t, testutils.BlockCommitmentsExist(database, i),
			"commitments at block %d should be deleted", i)
		assert.False(t, testutils.StateUpdateExists(database, i),
			"state update at block %d should be deleted", i)
		assert.False(t, testutils.TransactionsExist(database, i),
			"transactions at block %d should be deleted", i)
	}
	for i := endExclusive; i < totalBlocks; i++ {
		assert.True(t, testutils.BlockCommitmentsExist(database, i),
			"commitments at block %d should be untouched", i)
		assert.True(t, testutils.StateUpdateExists(database, i),
			"state update at block %d should be untouched", i)
		assert.True(t, testutils.TransactionsExist(database, i),
			"transactions at block %d should be untouched", i)
	}
}
