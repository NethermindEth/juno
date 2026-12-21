package sync_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	broadcastertestutils "github.com/NethermindEth/juno/broadcaster/testutils"
	"github.com/NethermindEth/juno/builder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/genesis"
	"github.com/NethermindEth/juno/starknet/compiler"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

const (
	waitInterval = 10 * time.Millisecond
	waitTimeout  = 5 * time.Second
	logLevel     = zap.PanicLevel
)

var network = &networks.Mainnet

type testBlockDataSource atomic.Value

func newTestBlockDataSource() *testBlockDataSource {
	source := testBlockDataSource{}
	source.setBlocks([]sync.CommittedBlock{})
	return &source
}

func (t *testBlockDataSource) BlockByNumber(ctx context.Context, blockNumber uint64) (sync.CommittedBlock, error) {
	blocks := t.getBlocks()
	if blockNumber >= uint64(len(blocks)) {
		return sync.CommittedBlock{}, errors.New("block not found")
	}

	return getBlock(blocks, blockNumber), nil
}

func (t *testBlockDataSource) BlockHeaderLatest(ctx context.Context) (*core.Header, error) {
	blocks := t.getBlocks()
	if len(blocks) == 0 {
		return nil, errors.New("no blocks")
	}

	return getBlock(blocks, uint64(len(blocks)-1)).Block.Header, nil
}

func (t *testBlockDataSource) setBlocks(blocks []sync.CommittedBlock) {
	(*atomic.Value)(t).Store(blocks)
}

func (t *testBlockDataSource) getBlocks() []sync.CommittedBlock {
	return (*atomic.Value)(t).Load().([]sync.CommittedBlock)
}

func getBlock(blocks []sync.CommittedBlock, blockNumber uint64) sync.CommittedBlock {
	committedBlock := blocks[blockNumber]
	committedBlock.Persisted = make(chan error, 1)
	return committedBlock
}

type blockGenerator struct {
	blocks     []sync.CommittedBlock
	database   *memory.Database
	blockchain *blockchain.Blockchain
	builder    *builder.Builder
	sequencer  uint64
}

func initGenesis(t *testing.T) (*memory.Database, sync.CommittedBlock) {
	t.Helper()

	database := memory.New()
	bc := blockchain.New(
		database,
		network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)

	genesisConfig, err := genesis.Read("../genesis/genesis_prefund_accounts.json")
	require.NoError(t, err)
	genesisConfig.Classes = []string{
		"../genesis/classes/strk.json", "../genesis/classes/account.json",
		"../genesis/classes/universaldeployer.json", "../genesis/classes/udacnt.json",
	}

	feeTokens := networks.DefaultFeeTokenAddresses
	chainInfo := vm.ChainInfo{
		ChainID:           network.L2ChainID,
		FeeTokenAddresses: feeTokens,
	}
	diff, classes, err := genesis.GenesisStateDiff(
		t.Context(),
		genesisConfig,
		vm.New(&chainInfo, false, log.NewNopZapLogger()),
		bc.Network(),
		vm.DefaultMaxGas,
		vm.DefaultMaxGas,
		statetestutils.UseNewState(),
		compiler.NewUnsafe(),
	)
	require.NoError(t, err)
	require.NoError(t, bc.StoreGenesis(&diff, classes))

	block, err := bc.BlockByNumber(0)
	require.NoError(t, err)

	stateUpdate, err := bc.StateUpdateByNumber(0)
	require.NoError(t, err)

	committedBlock := sync.CommittedBlock{
		Block:       block,
		StateUpdate: stateUpdate,
		NewClasses:  classes,
	}
	return database, committedBlock
}

func newBlockGenerator(
	blocks []sync.CommittedBlock,
	database *memory.Database,
	sequencer uint64,
) *blockGenerator {
	bc := blockchain.New(
		database,
		network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	builder := newTestBuilder(log.NewNopZapLogger(), bc)

	return &blockGenerator{
		blocks:     blocks,
		database:   database,
		blockchain: bc,
		builder:    builder,
		sequencer:  sequencer,
	}
}

func (b *blockGenerator) clone() *blockGenerator {
	return newBlockGenerator(slices.Clone(b.blocks), b.database.Copy(), b.sequencer+1)
}

func (b *blockGenerator) mine(t *testing.T, dataSource *testBlockDataSource, count int) {
	t.Helper()
	sequencer := felt.NewFromUint64[felt.Address](b.sequencer)
	buildParams := newTestBuildParams(sequencer)
	for range count {
		buildState, err := b.builder.InitPreconfirmedBlock(&buildParams)
		require.NoError(t, err)

		buildResult, err := b.builder.Finish(buildState)
		require.NoError(t, err)

		committedBlock := sync.CommittedBlock{
			Block:       buildResult.PreConfirmed.Block,
			StateUpdate: buildResult.PreConfirmed.StateUpdate,
			NewClasses:  buildResult.PreConfirmed.NewClasses,
		}

		b.blocks = append(b.blocks, committedBlock)

		commitments, err := b.blockchain.SanityCheckNewHeight(
			committedBlock.Block,
			committedBlock.StateUpdate,
			committedBlock.NewClasses,
		)
		require.NoError(t, err)

		err = b.blockchain.Store(
			committedBlock.Block,
			commitments,
			committedBlock.StateUpdate,
			committedBlock.NewClasses,
			core.EventsBloom(committedBlock.Block.Receipts),
		)
		require.NoError(t, err)
	}

	dataSource.setBlocks(b.blocks)
}

func newTestBuilder(logger log.Logger, bc *blockchain.Blockchain) *builder.Builder {
	feeTokens := networks.DefaultFeeTokenAddresses
	chainInfo := vm.ChainInfo{
		ChainID:           network.L2ChainID,
		FeeTokenAddresses: feeTokens,
	}
	executor := builder.NewExecutor(bc, vm.New(&chainInfo, false, logger), logger, false, true)
	builder := builder.New(bc, executor)
	return &builder
}

func newTestBuildParams(sequencer *felt.Address) builder.BuildParams {
	return builder.BuildParams{
		Builder:           *sequencer,
		Timestamp:         uint64(time.Now().Unix()),
		L2GasPriceFRI:     felt.One[felt.Felt](), // TODO: Implement this properly
		L1GasPriceWEI:     felt.One[felt.Felt](), // TODO: Implement this properly
		L1DataGasPriceWEI: felt.One[felt.Felt](), // TODO: Implement this properly
		EthToStrkRate:     felt.One[felt.Felt](), // TODO: Implement this properly
		L1DAMode:          core.Blob,             // TODO: Implement this properly
	}
}

func setup(
	t *testing.T,
	genesisDatabase *memory.Database,
	genesisBlock sync.CommittedBlock,
) (*blockGenerator, *testBlockDataSource, *blockchain.Blockchain) {
	t.Helper()

	blockGenerator, dataSource, blockchain := newFixture(t, genesisDatabase, genesisBlock)

	ctx, cancel := context.WithCancel(t.Context())
	result := startSynchronizer(t, ctx, blockchain, dataSource, nil)
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-result)
	})

	return blockGenerator, dataSource, blockchain
}

// newFixture returns a generator that has mined 10 blocks on top of the genesis block,
// a data source serving them, and an empty-but-for-genesis chain to sync them into.
func newFixture(
	t *testing.T,
	genesisDatabase *memory.Database,
	genesisBlock sync.CommittedBlock,
) (*blockGenerator, *testBlockDataSource, *blockchain.Blockchain) {
	t.Helper()

	dataSource := newTestBlockDataSource()
	blockGenerator := newBlockGenerator(
		[]sync.CommittedBlock{genesisBlock},
		genesisDatabase.Copy(),
		0,
	)
	blockGenerator.mine(t, dataSource, 10)

	blockchain := blockchain.New(
		genesisDatabase.Copy(),
		network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)

	return blockGenerator, dataSource, blockchain
}

// startSynchronizer runs a synchronizer until ctx is cancelled and returns Run's result.
func startSynchronizer(
	t *testing.T,
	ctx context.Context,
	bc *blockchain.Blockchain,
	dataSource sync.DataSource,
	listener sync.EventListener,
	opts ...sync.Option,
) <-chan error {
	t.Helper()

	logger, err := log.NewZapLogger(log.NewLevel(logLevel))
	require.NoError(t, err)

	opts = append([]sync.Option{
		sync.WithPreConfirmed(preconfirmed.WithPollInterval(0)),
		sync.WithBroadcasterKind(broadcastertestutils.Kind()),
	}, opts...)
	synchronizer := sync.New(bc, dataSource, nil, logger, opts...)
	if listener != nil {
		synchronizer.WithListener(listener)
	}

	result := make(chan error, 1)
	go func() { result <- synchronizer.Run(ctx) }()
	return result
}

func requireRunResult(t *testing.T, result <-chan error) error {
	t.Helper()

	select {
	case err := <-result:
		return err
	case <-time.After(waitTimeout):
		require.FailNow(t, "synchronizer did not stop")
		return nil
	}
}

func requireBlocks(t *testing.T, blockchain *blockchain.Blockchain, blocks []sync.CommittedBlock) {
	t.Helper()
	require.EventuallyWithT(
		t,
		func(c *assert.CollectT) {
			expectedHeight := uint64(len(blocks) - 1)
			height, err := blockchain.Height()
			require.NoError(c, err)
			require.Equal(c, expectedHeight, height)

			for i := range blocks {
				block, err := blockchain.BlockByNumber(uint64(i))
				require.NoError(c, err)
				require.Equal(c, blocks[i].Block.Header, block.Header)

				stateUpdate, err := blockchain.StateUpdateByNumber(uint64(i))
				require.NoError(c, err)
				require.Equal(c, blocks[i].StateUpdate, stateUpdate)
			}
		},
		waitTimeout,
		waitInterval,
	)
}

func testReorgWithImmediateReplacement(
	t *testing.T,
	genesisDatabase *memory.Database,
	genesisBlock sync.CommittedBlock,
	localLength,
	forkLength int,
) {
	t.Helper()

	oldFork, dataSource, blockchain := setup(t, genesisDatabase, genesisBlock)

	t.Run("First batch is synced", func(t *testing.T) {
		requireBlocks(t, blockchain, oldFork.blocks)
	})

	newFork := oldFork.clone()

	t.Run(fmt.Sprintf("Mine %d more blocks", localLength), func(t *testing.T) {
		oldFork.mine(t, dataSource, localLength)
		requireBlocks(t, blockchain, oldFork.blocks)
	})

	t.Run(fmt.Sprintf("Fork mine %d more blocks", forkLength), func(t *testing.T) {
		newFork.mine(t, dataSource, forkLength)
		requireBlocks(t, blockchain, newFork.blocks)
	})
}

func TestReorgDetection(t *testing.T) {
	genesisDatabase, genesisBlock := initGenesis(t)
	t.Run("Detect reorg when cannot fetch new block", func(t *testing.T) {
		oldFork, dataSource, blockchain := setup(t, genesisDatabase, genesisBlock)

		t.Run("First batch is synced", func(t *testing.T) {
			requireBlocks(t, blockchain, oldFork.blocks)
		})

		newFork := oldFork.clone()

		t.Run("Mine 5 more blocks", func(t *testing.T) {
			oldFork.mine(t, dataSource, 5)
			requireBlocks(t, blockchain, oldFork.blocks)
		})

		t.Run("Remove last 5 blocks, avoid reorg immediately", func(t *testing.T) {
			dataSource.setBlocks(newFork.blocks)
			requireBlocks(t, blockchain, oldFork.blocks)
		})

		t.Run("Add back 5 blocks, nothing changed", func(t *testing.T) {
			dataSource.setBlocks(oldFork.blocks)
			requireBlocks(t, blockchain, oldFork.blocks)
		})

		t.Run("Roll back 5 blocks and mine 2 blocks from fork", func(t *testing.T) {
			newFork.mine(t, dataSource, 2)
			requireBlocks(t, blockchain, newFork.blocks)
		})
	})

	t.Run("Fork has the same height as local chain", func(t *testing.T) {
		testReorgWithImmediateReplacement(t, genesisDatabase, genesisBlock, 5, 5)
	})

	t.Run("Fork is longer than local chain", func(t *testing.T) {
		testReorgWithImmediateReplacement(t, genesisDatabase, genesisBlock, 5, 10)
	})

	t.Run("Fork is shorter than local chain", func(t *testing.T) {
		testReorgWithImmediateReplacement(t, genesisDatabase, genesisBlock, 10, 5)
	})
}

func TestReorgL1Finality(t *testing.T) {
	genesisDatabase, genesisBlock := initGenesis(t)

	const (
		forkPoint   = 10 // the last block both chains share
		localLength = 5  // the local chain is 0..15
	)
	l1HeadAt := func(n uint64) *uint64 { return &n }

	tests := []struct {
		name        string
		l1Head      *uint64 // nil: no L1 head stored
		forkLength  int     // blocks the data source has above the fork point
		wantRefused bool
	}{
		{name: "fork longer, L1 head at the fork point", l1Head: l1HeadAt(forkPoint), forkLength: 6},
		{name: "fork shorter, L1 head at the fork point", l1Head: l1HeadAt(forkPoint), forkLength: 3},
		{
			name:        "fork longer, first block off the fork is L1-accepted",
			l1Head:      l1HeadAt(forkPoint + 1),
			forkLength:  6,
			wantRefused: true,
		},
		{
			name:        "fork shorter, first block off the fork is L1-accepted",
			l1Head:      l1HeadAt(forkPoint + 1),
			forkLength:  3,
			wantRefused: true,
		},
		{
			name:        "fork as long, two blocks off the fork are L1-accepted",
			l1Head:      l1HeadAt(forkPoint + 2),
			forkLength:  localLength,
			wantRefused: true,
		},
		{
			name:        "L1 head above the local head",
			l1Head:      l1HeadAt(100),
			forkLength:  6,
			wantRefused: true,
		},
		{name: "no L1 head", forkLength: 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldFork, dataSource, bc := newFixture(t, genesisDatabase, genesisBlock)

			var reverted atomic.Int64
			listener := &sync.SelectiveListener{OnReorgCb: func(uint64) { reverted.Add(1) }}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := startSynchronizer(
				t, ctx, bc, dataSource, listener, sync.WithL1Finality(true),
			)
			requireBlocks(t, bc, oldFork.blocks)

			newFork := oldFork.clone()
			oldFork.mine(t, dataSource, localLength)
			requireBlocks(t, bc, oldFork.blocks)

			if tt.l1Head != nil {
				require.NoError(t, bc.SetL1Head(&core.L1Head{
					BlockNumber: *tt.l1Head,
					BlockHash:   new(felt.Felt),
					StateRoot:   new(felt.StateRootHash),
				}))
			}
			newFork.mine(t, dataSource, tt.forkLength)

			if tt.wantRefused {
				require.ErrorIs(t, requireRunResult(t, result), sync.ErrReorgBelowL1Head)
				requireBlocks(t, bc, oldFork.blocks)
				assert.Zero(t, reverted.Load())
				return
			}

			requireBlocks(t, bc, newFork.blocks)
			assert.Equal(t, int64(localLength), reverted.Load())
			cancel()
			require.NoError(t, requireRunResult(t, result))
		})
	}
}

func TestReorgStopsWhenCancelled(t *testing.T) {
	genesisDatabase, genesisBlock := initGenesis(t)
	oldFork, dataSource, bc := newFixture(t, genesisDatabase, genesisBlock)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var reverted atomic.Int64
	listener := &sync.SelectiveListener{OnReorgCb: func(uint64) {
		reverted.Add(1)
		cancel()
	}}
	result := startSynchronizer(t, ctx, bc, dataSource, listener)
	requireBlocks(t, bc, oldFork.blocks)

	newFork := oldFork.clone()
	oldFork.mine(t, dataSource, 5)
	requireBlocks(t, bc, oldFork.blocks)

	// The reorg would revert blocks 15 down to 11; the context is cancelled at the first.
	newFork.mine(t, dataSource, 6)
	require.NoError(t, requireRunResult(t, result))

	assert.Equal(t, int64(1), reverted.Load())
	height, err := bc.Height()
	require.NoError(t, err)
	assert.Equal(t, uint64(len(oldFork.blocks)-2), height)
}
