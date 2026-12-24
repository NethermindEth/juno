package main_test

import (
	"strconv"
	"testing"

	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/clients/feeder"
	juno "github.com/NethermindEth/juno/cmd/juno"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/db/pebblev2"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var emptyCommitments = core.BlockCommitments{}

func TestDBCmd(t *testing.T) {
	t.Run("retrieve info when db contains block0", func(t *testing.T) {
		cmd := juno.DBInfoCmd()
		executeCmdInDB(t, cmd)
	})

	t.Run("inspect db when db contains block0", func(t *testing.T) {
		cmd := juno.DBSizeCmd()
		executeCmdInDB(t, cmd)
	})

	t.Run("revert db by 1 block", func(t *testing.T) {
		network := networks.Mainnet

		const (
			syncToBlock   = uint64(2)
			revertToBlock = syncToBlock - 1
		)

		cmd := juno.DBRevertCmd()
		cmd.Flags().String("db-path", "", "")
		cmd.Flags().Bool("new-state", false, "")

		dbPath := prepareDB(t, &network, syncToBlock)

		require.NoError(t, cmd.Flags().Set("db-path", dbPath))
		require.NoError(t, cmd.Flags().Set("to-block", strconv.Itoa(int(revertToBlock))))
		if statetestutils.UseNewState() {
			require.NoError(t, cmd.Flags().Set("new-state", "true"))
		}
		require.NoError(t, cmd.Execute())

		// unfortunately we cannot use blockchain from prepareDB because
		// inside revert cmd another pebble instance is used which will panic if there are other instances
		// that use the same db path
		db, err := pebblev2.New(dbPath)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, db.Close())
		})

		chain := blockchain.New(
			db,
			&network,
			blockchain.WithNewState(statetestutils.UseNewState()),
		)
		block, err := chain.Head()
		require.NoError(t, err)
		assert.Equal(t, revertToBlock, block.Number)
	})
}

func executeCmdInDB(t *testing.T, cmd *cobra.Command) {
	cmd.Flags().String("db-path", "", "")
	cmd.Flags().Bool("new-state", false, "")

	dbPath := prepareDB(t, &networks.Mainnet, 0)

	require.NoError(t, cmd.Flags().Set("db-path", dbPath))
	if statetestutils.UseNewState() {
		require.NoError(t, cmd.Flags().Set("new-state", "true"))
	}
	require.NoError(t, cmd.Execute())
}

func prepareDB(t *testing.T, network *networks.Network, syncToBlock uint64) string {
	client := feeder.NewTestClient(t, network)

	dbPath := t.TempDir()
	testDB, err := pebblev2.New(dbPath)
	require.NoError(t, err)

	chain := blockchain.New(
		testDB,
		network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	for blockNumber := uint64(0); blockNumber <= syncToBlock; blockNumber++ {
		block := adaptfeedertest.Block(t, client, blockNumber)
		stateUpdate := adaptfeedertest.StateUpdate(t, client, blockNumber)

		require.NoError(t, chain.Store(
			block,
			&emptyCommitments,
			stateUpdate,
			nil,
			core.EventsBloom(block.Receipts),
		))
	}
	require.NoError(t, testDB.Close())

	return dbPath
}

func TestDBRevert_AcrossBloomWindowOnPrunedDB(t *testing.T) {
	t.Parallel()
	network := networks.Integration
	last := core.NumBlocksPerFilter - 1
	syncToBlock := last + 1
	revertToBlock := last - 1

	dbPath := t.TempDir()
	testDB, err := pebblev2.New(dbPath)
	require.NoError(t, err)

	chain := blockchain.New(
		testDB,
		&network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	zero := func() *felt.Felt { return new(felt.Felt) }
	parent := zero()
	for n := range syncToBlock + 1 {
		block := &core.Block{
			Header: &core.Header{
				ParentHash:       parent,
				Number:           n,
				Timestamp:        n + 1,
				SequencerAddress: new(felt.Address),
				L1GasPriceETH:    zero(),
				L1GasPriceSTRK:   zero(),
				L1DataGasPrice:   &core.GasPrice{PriceInFri: zero(), PriceInWei: zero()},
				L2GasPrice:       &core.GasPrice{PriceInFri: zero(), PriceInWei: zero()},
				L1DAMode:         core.Calldata,
				ProtocolVersion:  core.Ver0_14_0.String(),
			},
			Transactions: []core.Transaction{},
			Receipts:     []*core.TransactionReceipt{},
		}
		sd := core.EmptyStateDiff()
		su := &core.StateUpdate{OldRoot: new(felt.StateRootHash), StateDiff: &sd}
		require.NoError(t, chain.Finalise(block, su, nil, nil, core.EventsBloom(block.Receipts)))
		parent = block.Hash
	}

	// Simulate a pruned DB where block 0's receipts are no longer present.
	require.NoError(t, core.BlockTransactionsBucket.Delete(testDB, 0))
	_, err = core.GetReceiptsByBlockNumber(testDB, 0)
	require.ErrorIs(t, err, db.ErrKeyNotFound)
	require.NoError(t, testDB.Close())

	cmd := juno.DBRevertCmd()
	cmd.Flags().String("db-path", "", "")
	cmd.Flags().Bool("new-state", false, "")
	require.NoError(t, cmd.Flags().Set("db-path", dbPath))
	require.NoError(t, cmd.Flags().Set("to-block", strconv.FormatUint(revertToBlock, 10)))
	if statetestutils.UseNewState() {
		require.NoError(t, cmd.Flags().Set("new-state", "true"))
	}
	require.NoError(t, cmd.Execute())

	reopened, err := pebblev2.New(dbPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, reopened.Close())
	})
	reopenedChain := blockchain.New(
		reopened,
		&network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	head, err := reopenedChain.Head()
	require.NoError(t, err)
	assert.Equal(t, revertToBlock, head.Number)
}
