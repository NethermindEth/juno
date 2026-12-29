package sync_test

import (
	"context"
	"errors"
	gosync "sync"
	"testing"
	"time"

	"github.com/NethermindEth/juno/adapters/adaptfeeder"
	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/broadcaster"
	broadcastertestutils "github.com/NethermindEth/juno/broadcaster/testutils"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const timeout = time.Second

func TestNoopSynchronizerPreConfirmedChain(t *testing.T) {
	_, err := new(sync.NoopSynchronizer).RequestPreConfirmedChain()
	require.ErrorIs(t, err, pending.ErrPreConfirmedNotFound)
}

func TestSyncStopsAtBlock(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)
	gw := adaptfeeder.New(client)
	bc := blockchain.New(
		memory.New(),
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	// The gateway also has block 2, so stopping at 1 leaves a block behind.
	const stopAt = 1

	for _, name := range []string{"syncs up to the block", "already at the block"} {
		t.Run(name, func(t *testing.T) {
			dataSource := &unreliableDataSource{
				DataSource: sync.NewFeederGatewayDataSource(bc, gw),
			}
			synchronizer := sync.New(
				bc,
				dataSource,
				gw,
				log.NewNopZapLogger(),
				sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
				sync.WithBroadcasterKind(broadcastertestutils.Kind()),
				sync.WithStopAtBlock(stopAt),
			)
			ctx, cancel := context.WithTimeout(t.Context(), 10*timeout)
			defer cancel()

			require.NoError(t, synchronizer.Run(ctx))
			require.NoError(t, ctx.Err(), "Run must return by itself")

			height, err := bc.Height()
			require.NoError(t, err)
			require.Equal(t, uint64(stopAt), height)
		})
	}
}

func TestSyncBlocks(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)
	gw := adaptfeeder.New(client)
	testBlockchain := func(t *testing.T, bc *blockchain.Blockchain) {
		t.Helper()
		headBlock, err := bc.Head()
		require.NoError(t, err)

		height := int(headBlock.Number)
		assert.Equal(t, 2, height)
		for height >= 0 {
			b := adaptfeedertest.Block(t, client, uint64(height))

			block, err := bc.BlockByNumber(uint64(height))
			require.NoError(t, err)

			assert.Equal(t, b, block)
			height--
		}
	}
	logger := log.NewNopZapLogger()
	t.Run("sync multiple blocks in an empty db", func(t *testing.T) {
		testDB := memory.New()
		bc := blockchain.New(
			testDB,
			&networks.Mainnet,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)
		dataSource := sync.NewFeederGatewayDataSource(bc, gw)
		synchronizer := sync.New(
			bc,
			dataSource,
			gw,
			logger,
			sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
			sync.WithBroadcasterKind(broadcastertestutils.Kind()),
		)
		ctx, cancel := context.WithTimeout(t.Context(), timeout)

		require.NoError(t, synchronizer.Run(ctx))
		cancel()

		testBlockchain(t, bc)
	})

	t.Run("sync multiple blocks in a non-empty db", func(t *testing.T) {
		testDB := memory.New()
		bc := blockchain.New(
			testDB,
			&networks.Mainnet,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)
		b0 := adaptfeedertest.Block(t, client, 0)
		s0 := adaptfeedertest.StateUpdate(t, client, 0)
		require.NoError(t, bc.Store(
			b0,
			&core.BlockCommitments{},
			s0,
			nil,
			core.EventsBloom(b0.Receipts),
		))

		dataSource := sync.NewFeederGatewayDataSource(bc, gw)
		synchronizer := sync.New(
			bc,
			dataSource,
			gw,
			logger,
			sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
			sync.WithBroadcasterKind(broadcastertestutils.Kind()),
		)
		ctx, cancel := context.WithTimeout(t.Context(), timeout)

		require.NoError(t, synchronizer.Run(ctx))
		cancel()

		testBlockchain(t, bc)
	})

	t.Run("sync multiple blocks, with an unreliable gw", func(t *testing.T) {
		testDB := memory.New()
		bc := blockchain.New(
			testDB,
			&networks.Mainnet,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)

		dataSource := &unreliableDataSource{DataSource: sync.NewFeederGatewayDataSource(bc, gw)}
		synchronizer := sync.New(
			bc,
			dataSource,
			gw,
			logger,
			sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
			sync.WithBroadcasterKind(broadcastertestutils.Kind()),
		)
		ctx, cancel := context.WithTimeout(t.Context(), 2*timeout)

		require.NoError(t, synchronizer.Run(ctx))
		cancel()

		testBlockchain(t, bc)
	})
}

// unreliableDataSource fails BlockByNumber in a fixed pattern before it lets
// each height through, so the synchronizer's retry path gets exercised.
type unreliableDataSource struct {
	sync.DataSource
	mu            gosync.Mutex
	syncingHeight uint64
	reqCount      int
}

func (u *unreliableDataSource) BlockByNumber(
	ctx context.Context,
	height uint64,
) (sync.CommittedBlock, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	// reject any other requests
	if height != u.syncingHeight {
		return sync.CommittedBlock{}, errors.New("try again")
	}

	u.reqCount++
	if u.reqCount == 1 {
		return sync.CommittedBlock{}, errors.New("try again")
	}

	committed, err := u.DataSource.BlockByNumber(ctx, height)
	if err != nil {
		return sync.CommittedBlock{}, err
	}

	switch u.reqCount {
	case 2:
		committed.StateUpdate.BlockHash = new(felt.Felt) // fail sanity checks
	case 3:
		committed.StateUpdate.OldRoot = felt.NewFromUint64[felt.StateRootHash](1) // fail store
	default:
		u.reqCount = 0
		u.syncingHeight++
	}

	return committed, nil
}

func TestStartingBlockHeaderFallsBackToBlockchain(t *testing.T) {
	testDB := memory.New()
	bc := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)

	startingHeader := &core.Header{Number: 1, Hash: felt.NewFromUint64[felt.Felt](1)}
	require.NoError(t, core.ChainHeightBucket.Put(testDB, struct{}{}, new(uint64(0))))
	require.NoError(t, core.BlockHeadersByNumberBucket.Put(
		testDB,
		startingHeader.Number,
		startingHeader,
	))

	dataSource := newTestBlockDataSource()
	dataSource.setBlocks([]sync.CommittedBlock{
		{Block: &core.Block{Header: &core.Header{Number: 0}}},
		{Block: &core.Block{Header: startingHeader}},
		{Block: &core.Block{Header: &core.Header{Number: 2, Hash: felt.NewFromUint64[felt.Felt](2)}}},
	})

	synchronizer := sync.New(
		bc,
		dataSource,
		nil,
		log.NewNopZapLogger(),
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithReadOnlyBlockchain(true),
	)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- synchronizer.Run(ctx)
	}()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		header, err := synchronizer.StartingBlockHeader()
		assert.NoError(c, err)
		assert.Equal(c, startingHeader, header)
	}, timeout, 10*time.Millisecond)

	require.NoError(t, core.BlockHeadersByNumberBucket.Delete(testDB, startingHeader.Number))
	header, err := synchronizer.StartingBlockHeader()
	require.NoError(t, err)
	require.Equal(t, startingHeader, header)

	cancel()
	require.NoError(t, <-done)
}

func TestStartingBlockHeaderCachesStoredHeader(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)
	gw := adaptfeeder.New(client)
	block0 := adaptfeedertest.Block(t, client, 0)

	testDB := memory.New()
	bc := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	dataSource := sync.NewFeederGatewayDataSource(bc, gw)
	synchronizer := sync.New(
		bc,
		dataSource,
		gw,
		log.NewNopZapLogger(),
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
	)

	storedStartingBlock := make(chan struct{}, 1)
	synchronizer.WithListener(&sync.SelectiveListener{
		OnSyncStepDoneCb: func(op string, blockNum uint64, took time.Duration) {
			if op == sync.OpStore && blockNum == 0 {
				storedStartingBlock <- struct{}{}
			}
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- synchronizer.Run(ctx)
	}()

	select {
	case <-storedStartingBlock:
	case <-time.After(timeout):
		t.Fatal("starting block was not stored")
	}

	// Delete before canceling because sync shutdown clears the cached starting header.
	require.NoError(t, core.BlockHeadersByNumberBucket.Delete(testDB, block0.Number))
	header, err := synchronizer.StartingBlockHeader()
	require.NoError(t, err)
	require.Equal(t, block0.Header, header)

	cancel()
	require.NoError(t, <-done)
}

func TestStartingBlockHeaderNotRunning(t *testing.T) {
	testDB := memory.New()
	bc := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	synchronizer := sync.New(
		bc,
		newTestBlockDataSource(),
		nil,
		log.NewNopZapLogger(),
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithReadOnlyBlockchain(true),
	)

	header, err := synchronizer.StartingBlockHeader()
	require.Error(t, err)
	require.Nil(t, header)
}

func TestStartingBlockHeaderFallbackUnavailable(t *testing.T) {
	testDB := memory.New()
	bc := blockchain.New(
		testDB,
		&networks.Mainnet,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	dataSource := newTestBlockDataSource()
	dataSource.setBlocks([]sync.CommittedBlock{
		{Block: &core.Block{Header: &core.Header{Number: 0, Hash: felt.NewFromUint64[felt.Felt](0)}}},
	})
	synchronizer := sync.New(
		bc,
		dataSource,
		nil,
		log.NewNopZapLogger(),
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithReadOnlyBlockchain(true),
	)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- synchronizer.Run(ctx)
	}()

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.NotNil(c, synchronizer.HighestBlockHeader())
	}, timeout, 10*time.Millisecond)

	header, err := synchronizer.StartingBlockHeader()
	require.ErrorIs(t, err, db.ErrKeyNotFound)
	require.Nil(t, header)

	cancel()
	require.NoError(t, <-done)
}

func TestReorg(t *testing.T) {
	mainClient := feeder.NewTestClient(t, &networks.Mainnet)
	mainGw := adaptfeeder.New(mainClient)

	sepoliaClient := feeder.NewTestClient(t, &networks.Sepolia)
	sepoliaGw := adaptfeeder.New(sepoliaClient)

	testDB := memory.New()

	// sync to Sepolia for 2 blocks
	bc := blockchain.New(
		testDB,
		&networks.Sepolia,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	dataSource := sync.NewFeederGatewayDataSource(bc, sepoliaGw)
	synchronizer := sync.New(
		bc,
		dataSource,
		sepoliaGw,
		log.NewNopZapLogger(),
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithBroadcasterKind(broadcastertestutils.Kind()),
	)

	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	require.NoError(t, synchronizer.Run(ctx))
	cancel()

	t.Run("resync to mainnet with the same db", func(t *testing.T) {
		bc := blockchain.New(
			testDB,
			&networks.Mainnet,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)

		// Ensure current head is Sepolia head
		head, err := bc.HeadsHeader()
		require.NoError(t, err)
		require.Equal(
			t,
			felt.NewUnsafeFromString[felt.Felt](
				"0x5c627d4aeb51280058bed93c7889bce78114d63baad1be0f0aeb32496d5f19c",
			),
			head.Hash,
		)
		sepoliaEnd := head
		sepoliaStart, err := bc.BlockHeaderByNumber(0)
		require.NoError(t, err)

		dataSource := sync.NewFeederGatewayDataSource(bc, mainGw)
		synchronizer = sync.New(
			bc,
			dataSource,
			mainGw,
			log.NewNopZapLogger(),
			sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
			sync.WithBroadcasterKind(broadcastertestutils.Kind()),
		)
		reorgSource := synchronizer.ReorgsSource().NewSubscribable(
			broadcaster.LagPolicyDrop[*sync.ReorgBlockRange],
		)
		sub := reorgSource.Subscribe()
		// Use a generous timeout with early cancellation once the expected block is stored.
		// The reorg flow (detect mismatch → revert → re-sync 3 blocks) needs more than 1s on slow CI.
		ctx, cancel = context.WithTimeout(t.Context(), 30*time.Second)
		go func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if h, err := bc.Height(); err == nil && h >= 2 {
						cancel()
						return
					}
				}
			}
		}()
		require.NoError(t, synchronizer.Run(ctx))
		cancel()

		// After syncing (and reorging) the current head should be at mainnet
		head, err = bc.HeadsHeader()
		require.NoError(t, err)
		require.Equal(
			t,
			felt.NewUnsafeFromString[felt.Felt](
				"0x4e1f77f39545afe866ac151ac908bd1a347a2a8a7d58bef1276db4f06fdf2f6",
			),
			head.Hash,
		)

		// Validate reorg event
		got, ok := <-sub.Recv()
		require.True(t, ok)
		assert.Equal(t, sepoliaEnd.Hash, got.EndBlockHash)
		assert.Equal(t, sepoliaEnd.Number, got.EndBlockNum)
		assert.Equal(t, sepoliaStart.Hash, got.StartBlockHash)
		assert.Equal(t, sepoliaStart.Number, got.StartBlockNum)
	})
}

func TestSubscribeNewHeads(t *testing.T) {
	t.Parallel()
	testDB := memory.New()
	logger := log.NewNopZapLogger()
	network := networks.Mainnet
	chain := blockchain.New(
		testDB,
		&network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	feeder := feeder.NewTestClient(t, &network)
	gw := adaptfeeder.New(feeder)
	dataSource := sync.NewFeederGatewayDataSource(chain, gw)
	syncer := sync.New(
		chain,
		dataSource,
		gw,
		logger,
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithBroadcasterKind(broadcastertestutils.Kind()),
	)

	newHeadsSource := syncer.NewHeadsSource().NewSubscribable(
		broadcaster.LagPolicyDrop[*core.WithBloom[*core.Block]],
	)
	sub := newHeadsSource.Subscribe()

	// Receive on new block.
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	require.NoError(t, syncer.Run(ctx))
	cancel()
	got, ok := <-sub.Recv()
	require.True(t, ok)
	// The subscription keeps the last delivered head, so which block number
	// surfaces depends on delivery timing; assert it is the correct canonical
	// block for whatever height was received.
	want := adaptfeedertest.Block(t, feeder, got.Value.Number)

	require.Equal(t, want, got.Value)
	sub.Unsubscribe()
}

func TestPreConfirmed(t *testing.T) {
	t.Parallel()
	logger := log.NewNopZapLogger()
	client := feeder.NewTestClient(t, &networks.Mainnet)

	// The stored-snapshot fast path is covered by the poller tests in
	// sync/preconfirmed/poller_test.go, which fill the chain through Run's
	// pre-confirmed poller and read it back with RequestPreConfirmedChain.

	t.Run("Returns empty pre_confirmed when nothing stored", func(t *testing.T) {
		t.Parallel()
		testDB := memory.New()
		bc := blockchain.New(
			testDB,
			&networks.Mainnet,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)
		b0 := adaptfeedertest.Block(t, client, 0)
		s0 := adaptfeedertest.StateUpdate(t, client, 0)
		require.NoError(t, bc.Store(
			b0,
			&core.BlockCommitments{},
			s0,
			nil,
			core.EventsBloom(b0.Receipts),
		))

		synchronizer := sync.New(
			bc, nil, nil, logger, sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		)
		head, err := bc.HeadsHeader()
		require.NoError(t, err)

		result, err := synchronizer.RequestPreConfirmedChain()
		require.NoError(t, err)
		require.Equal(t, 1, result.Length())
		tip := result.Head()
		require.Equal(t, head.Number+1, tip.Block.Number)
		require.Empty(t, tip.Block.Transactions)
	})
}
