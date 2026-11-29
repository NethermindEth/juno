package rpcv10_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	junosync "github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

// mustNewChain builds a pre_confirmed ChainReader from statically valid test
// entries, failing the test if NewChain rejects them.
func mustNewChain(t *testing.T, entries ...*pending.PreConfirmed) preconfirmed.ChainReader {
	t.Helper()
	chain, err := preconfirmed.NewChain(entries...)
	require.NoError(t, err)
	return chain
}

// emptyPreConfirmedChain is a pre_confirmed chain that holds no transactions, as the poller
// stores before it has seen any for the slot above the head.
func emptyPreConfirmedChain(t *testing.T) preconfirmed.ChainReader {
	t.Helper()
	stateDiff := core.EmptyStateDiff()
	empty := pending.NewPreConfirmed(
		&core.Block{Header: &core.Header{Number: 1}},
		&core.StateUpdate{StateDiff: &stateDiff},
		nil,
		"",
	)
	return mustNewChain(t, &empty)
}

type blockTestCase struct {
	description   string
	block         *core.Block
	commitments   *core.BlockCommitments
	stateUpdate   *core.StateUpdate
	blockID       *rpc.BlockID
	l1Head        *core.L1Head
	blockStatus   rpc.BlockStatus
	responseFlags rpc.ResponseFlags
	// preConfirmedBase holds extra pre_confirmed entries below the tip; when set,
	// the pre_confirmed mock returns a multi-entry chain and the handler must
	// still resolve to the TIP block.
	preConfirmedBase []*pending.PreConfirmed
}

func createBlockTestCases(
	block *core.Block,
	commitments *core.BlockCommitments,
	stateUpdate *core.StateUpdate,
) []blockTestCase {
	blockIDLatest := rpc.BlockIDLatest()
	blockIDHash := rpc.BlockIDFromHash(block.Hash)
	blockIDNumber := rpc.BlockIDFromNumber(block.Number)
	blockIDL1Accepted := rpc.BlockIDL1Accepted()
	blockIDPreConfirmed := rpc.BlockIDPreConfirmed()
	return []blockTestCase{
		{
			description: "blockID - latest",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDLatest,
			l1Head:      nil,
			blockStatus: rpc.BlockAcceptedL2,
		},
		{
			description: "blockID - hash",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDHash,
			l1Head:      nil,
			blockStatus: rpc.BlockAcceptedL2,
		},
		{
			description: "blockID - number",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDNumber,
			l1Head:      nil,
			blockStatus: rpc.BlockAcceptedL2,
		},
		{
			description: "blockID - number accepted on l1",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDNumber,
			l1Head: &core.L1Head{
				BlockNumber: block.Number,
				BlockHash:   block.Hash,
				StateRoot:   block.GlobalStateRoot,
			},
			blockStatus: rpc.BlockAcceptedL1,
		},
		{
			description: "blockID - l1_accepted",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDL1Accepted,
			l1Head: &core.L1Head{
				BlockNumber: block.Number,
				BlockHash:   block.Hash,
				StateRoot:   block.GlobalStateRoot,
			},
			blockStatus: rpc.BlockAcceptedL1,
		},
		{
			description: "blockID - l1_accepted bounded to chain height when L1 is ahead",
			block:       block,
			commitments: commitments,
			stateUpdate: stateUpdate,
			blockID:     &blockIDL1Accepted,
			l1Head: &core.L1Head{
				BlockNumber: block.Number + 10,
				BlockHash:   block.Hash,
				StateRoot:   block.GlobalStateRoot,
			},
			blockStatus: rpc.BlockAcceptedL1,
		},
		{
			description: "blockID - pre_confirmed",
			block:       block,
			commitments: nil,
			stateUpdate: nil,
			blockID:     &blockIDPreConfirmed,
			l1Head:      nil,
			blockStatus: rpc.BlockPreConfirmed,
		},
		{
			description: "blockID - pre_confirmed multi-block chain returns tip",
			block:       block,
			commitments: nil,
			stateUpdate: nil,
			blockID:     &blockIDPreConfirmed,
			l1Head:      nil,
			blockStatus: rpc.BlockPreConfirmed,
			preConfirmedBase: []*pending.PreConfirmed{
				{Block: &core.Block{Header: &core.Header{Number: block.Number - 1}}},
			},
		},
	}
}

func createBlockResponseFlagsTestCases(
	block *core.Block,
	commitments *core.BlockCommitments,
	stateUpdate *core.StateUpdate,
) []blockTestCase {
	blockIDNumber := rpc.BlockIDFromNumber(block.Number)
	return []blockTestCase{
		{
			description:   "response flags - without IncludeProofFacts",
			block:         block,
			commitments:   commitments,
			stateUpdate:   stateUpdate,
			blockID:       &blockIDNumber,
			l1Head:        nil,
			blockStatus:   rpc.BlockAcceptedL2,
			responseFlags: rpc.ResponseFlags{},
		},
		{
			description:   "response flags - with IncludeProofFacts",
			block:         block,
			commitments:   commitments,
			stateUpdate:   stateUpdate,
			blockID:       &blockIDNumber,
			l1Head:        nil,
			blockStatus:   rpc.BlockAcceptedL2,
			responseFlags: rpc.ResponseFlags{IncludeProofFacts: true},
		},
	}
}

// assertCommittedBlockHeader asserts that the RPC block header matches the core block header
func assertCommittedBlockHeader(
	t *testing.T,
	expectedBlock *core.Block,
	expectedCommitments *core.BlockCommitments,
	stateDiffLen uint64,
	actual *rpc.BlockHeader,
) {
	t.Helper()

	assert.Equal(t, expectedBlock.Hash, actual.Hash)
	assert.Equal(t, expectedBlock.ParentHash, actual.ParentHash)
	assert.Equal(t, expectedBlock.Number, *actual.Number)
	assert.Equal(t, expectedBlock.GlobalStateRoot, actual.NewRoot)
	assert.Equal(t, expectedBlock.Timestamp, actual.Timestamp)
	assert.Equal(t, expectedBlock.SequencerAddress, actual.SequencerAddress)
	assert.Equal(t, nilToOne(expectedBlock.L1GasPriceETH), actual.L1GasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L1GasPriceSTRK), actual.L1GasPrice.InFri)
	assert.Equal(t, nilToOne(expectedBlock.L1DataGasPrice.PriceInWei), actual.L1DataGasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L1DataGasPrice.PriceInFri), actual.L1DataGasPrice.InFri)
	assert.Equal(t, nilToOne(expectedBlock.L2GasPrice.PriceInWei), actual.L2GasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L2GasPrice.PriceInFri), actual.L2GasPrice.InFri)
	var expectedl1DAMode rpc.L1DAMode
	switch expectedBlock.L1DAMode {
	case core.Blob:
		expectedl1DAMode = rpc.Blob
	case core.Calldata:
		expectedl1DAMode = rpc.Calldata
	}
	assert.Equal(t, expectedl1DAMode, actual.L1DAMode)
	assert.Equal(t, expectedBlock.ProtocolVersion, actual.StarknetVersion)
	assert.Equal(
		t,
		(*felt.Hash)(nilToZero(expectedCommitments.TransactionCommitment)),
		actual.TransactionCommitment,
	)
	assert.Equal(
		t,
		(*felt.Hash)(nilToZero(expectedCommitments.EventCommitment)),
		actual.EventCommitment,
	)
	assert.Equal(
		t,
		(*felt.Hash)(nilToZero(expectedCommitments.ReceiptCommitment)),
		actual.ReceiptCommitment,
	)
	assert.Equal(
		t,
		(*felt.Hash)(nilToZero(expectedCommitments.StateDiffCommitment)),
		actual.StateDiffCommitment,
	)
	assert.Equal(t, stateDiffLen, *actual.StateDiffLength)
	assert.Equal(t, expectedBlock.TransactionCount, *actual.TransactionCount)
	assert.Equal(t, expectedBlock.EventCount, *actual.EventCount)
}

// assertPreConfirmedBlockHeader asserts that the RPC block header matches
// the core block header for pre-confirmed blocks
func assertPreConfirmedBlockHeader(
	t *testing.T,
	expectedBlock *core.Block,
	actual *rpc.BlockHeader,
) {
	t.Helper()

	assert.Equal(t, expectedBlock.Number, *actual.Number)
	assert.Equal(t, expectedBlock.Timestamp, actual.Timestamp)
	assert.Equal(t, expectedBlock.SequencerAddress, actual.SequencerAddress)
	assert.Equal(t, nilToOne(expectedBlock.L1GasPriceETH), actual.L1GasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L1GasPriceSTRK), actual.L1GasPrice.InFri)
	assert.Equal(t, nilToOne(expectedBlock.L1DataGasPrice.PriceInWei), actual.L1DataGasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L1DataGasPrice.PriceInFri), actual.L1DataGasPrice.InFri)
	assert.Equal(t, nilToOne(expectedBlock.L2GasPrice.PriceInWei), actual.L2GasPrice.InWei)
	assert.Equal(t, nilToOne(expectedBlock.L2GasPrice.PriceInFri), actual.L2GasPrice.InFri)
	assert.Equal(t, expectedBlock.ProtocolVersion, actual.StarknetVersion)
	var expectedl1DAMode rpc.L1DAMode
	switch expectedBlock.L1DAMode {
	case core.Blob:
		expectedl1DAMode = rpc.Blob
	case core.Calldata:
		expectedl1DAMode = rpc.Calldata
	}
	assert.Equal(t, expectedl1DAMode, actual.L1DAMode)

	assert.Nil(t, actual.Hash)
	assert.Nil(t, actual.ParentHash)
	assert.Nil(t, actual.NewRoot)

	assert.Nil(t, actual.TransactionCommitment)
	assert.Nil(t, actual.EventCommitment)
	assert.Nil(t, actual.ReceiptCommitment)
	assert.Nil(t, actual.StateDiffCommitment)
	assert.Nil(t, actual.StateDiffLength)
	assert.Nil(t, actual.TransactionCount)
	assert.Nil(t, actual.EventCount)
}

// assertBlockWithTxHashes asserts that BlockWithTxHashes matches the expected core block
func assertBlockWithTxHashes(
	t *testing.T,
	expectedBlock *core.Block,
	expectedStatus rpc.BlockStatus,
	expectedCommitments *core.BlockCommitments,
	expectedStateUpdate *core.StateUpdate,
	actual *rpc.BlockWithTxHashes,
) {
	t.Helper()
	assert.Equal(t, expectedStatus, actual.Status)
	if expectedStatus == rpc.BlockPreConfirmed {
		assertPreConfirmedBlockHeader(t, expectedBlock, &actual.BlockHeader)
	} else {
		assertCommittedBlockHeader(
			t,
			expectedBlock,
			expectedCommitments,
			expectedStateUpdate.StateDiff.Length(),
			&actual.BlockHeader,
		)
	}

	assertTransactionHashesEq(t, expectedBlock.Transactions, actual.TxnHashes)
}

func assertBlockWithTxs(
	t *testing.T,
	expectedBlock *core.Block,
	expectedCommitments *core.BlockCommitments,
	stateUpdate *core.StateUpdate,
	expectedStatus rpc.BlockStatus,
	actual *rpc.BlockWithTxs,
	responseFlags rpc.ResponseFlags,
) {
	t.Helper()
	assert.Equal(t, expectedStatus, actual.Status)
	if expectedStatus == rpc.BlockPreConfirmed {
		assertPreConfirmedBlockHeader(t, expectedBlock, &actual.BlockHeader)
	} else {
		assertCommittedBlockHeader(
			t,
			expectedBlock,
			expectedCommitments,
			stateUpdate.StateDiff.Length(),
			&actual.BlockHeader,
		)
	}
	includeProofFacts := responseFlags.IncludeProofFacts
	assertTransactionsEq(t, expectedBlock.Transactions, actual.Transactions, includeProofFacts)
}

func assertTransactionsEq(
	t *testing.T,
	expectedTransactions []core.Transaction,
	actualTransactions []rpc.Transaction,
	includeProofFacts bool,
) {
	t.Helper()
	require.Equal(t, len(expectedTransactions), len(actualTransactions))
	for i, expectedTransaction := range expectedTransactions {
		require.Equal(t, expectedTransaction.Hash(), actualTransactions[i].Hash)
		adaptedTransaction := rpc.AdaptTransaction(expectedTransaction, includeProofFacts)
		require.Equal(t, adaptedTransaction, actualTransactions[i])
	}
}

func assertTransactionHashesEq(
	t *testing.T,
	expectedTransactions []core.Transaction,
	actualTransactionHashes []felt.TransactionHash,
) {
	t.Helper()
	require.Equal(t, len(expectedTransactions), len(actualTransactionHashes))
	for i, expectedTransaction := range expectedTransactions {
		require.Equal(t, *expectedTransaction.Hash(), actualTransactionHashes[i])
	}
}

func assertTransactionsWithReceiptsEq(
	t *testing.T,
	expectedBlock *core.Block,
	expectedTxnFinalityStatus rpc.TxnFinalityStatus,
	actual []rpc.TransactionWithReceipt,
	responseFlags rpc.ResponseFlags,
) {
	t.Helper()
	require.Equal(t, len(expectedBlock.Receipts), len(actual))
	for i, expectedReceipt := range expectedBlock.Receipts {
		require.Equal(t, expectedReceipt.TransactionHash, actual[i].Receipt.Hash)
		adaptedTransaction := rpc.AdaptTransaction(
			expectedBlock.Transactions[i],
			responseFlags.IncludeProofFacts,
		)
		adaptedTransaction.Hash = nil
		adaptedReceipt := rpc.AdaptReceipt(
			expectedReceipt,
			expectedBlock.Transactions[i],
			expectedTxnFinalityStatus,
		)

		actualTx := actual[i].Transaction
		require.Equal(t, adaptedTransaction, actualTx)
		require.Equal(t, adaptedReceipt, actual[i].Receipt)
	}
}

func blockStatusToTxnFinalityStatus(blockStatus rpc.BlockStatus) rpc.TxnFinalityStatus {
	switch blockStatus {
	case rpc.BlockAcceptedL1:
		return rpc.TxnAcceptedOnL1
	case rpc.BlockAcceptedL2:
		return rpc.TxnAcceptedOnL2
	}
	return rpc.TxnPreConfirmed
}

func assertBlockWithReceipts(
	t *testing.T,
	expectedBlock *core.Block,
	expectedStatus rpc.BlockStatus,
	expectedCommitments *core.BlockCommitments,
	expectedStateUpdate *core.StateUpdate,
	actual *rpc.BlockWithReceipts,
	responseFlags rpc.ResponseFlags,
) {
	t.Helper()
	assert.Equal(t, expectedStatus, actual.Status)
	if expectedStatus == rpc.BlockPreConfirmed {
		assertPreConfirmedBlockHeader(t, expectedBlock, &actual.BlockHeader)
	} else {
		assertCommittedBlockHeader(
			t,
			expectedBlock,
			expectedCommitments,
			expectedStateUpdate.StateDiff.Length(),
			&actual.BlockHeader,
		)
	}
	assertTransactionsWithReceiptsEq(
		t,
		expectedBlock,
		blockStatusToTxnFinalityStatus(expectedStatus),
		actual.Transactions,
		responseFlags,
	)
}

func setupMockBlockTest(
	t *testing.T,
	mockChain *mocks.MockReader,
	mockSyncReader *mocks.MockSyncReader,
	block *core.Block,
	commitments *core.BlockCommitments,
	blockID *rpc.BlockID,
	l1Head *core.L1Head,
	preConfirmedBase ...*pending.PreConfirmed,
) {
	switch {
	case blockID.IsPreConfirmed():
		// pre_confirmed status is derived without reading the L1 head
		mockChain.EXPECT().L1Head().Return(core.L1Head{}, nil).Times(0)
	case l1Head == nil:
		mockChain.EXPECT().L1Head().Return(core.L1Head{}, db.ErrKeyNotFound).Times(1)
	case blockID.IsL1Accepted():
		// the l1_accepted tag resolves to a block number, then blockStatus reads again
		mockChain.EXPECT().L1Head().Return(*l1Head, nil).Times(2)
	default:
		mockChain.EXPECT().L1Head().Return(*l1Head, nil).Times(1)
	}

	// if pre_confirmed do not mock commitments
	if !blockID.IsPreConfirmed() {
		mockChain.EXPECT().BlockCommitmentsByNumber(block.Number).Return(commitments, nil)
	}

	transactionHashes := transactionHashesOf(block.Transactions)

	switch {
	case blockID.IsPreConfirmed():
		// Append the tip (built from block) after any caller-provided base
		// entries. The handler must resolve pre_confirmed to the TIP (the last
		// entry), not a base entry or an aggregate.
		tipEntry := rpc.CreateTestPreConfirmed(t, block, int(block.TransactionCount))
		entries := append(append([]*pending.PreConfirmed{}, preConfirmedBase...), &tipEntry)
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, entries...), nil).MaxTimes(1)
	case blockID.IsLatest():
		mockChain.EXPECT().Head().Return(block, nil).MaxTimes(1)
		mockChain.EXPECT().HeadsHeader().Return(block.Header, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionsByBlockNumber(block.Number).Return(
			block.Transactions, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionHashesByBlockNumber(block.Number).Return(
			transactionHashes, nil).MaxTimes(1)
	case blockID.IsHash():
		mockChain.EXPECT().BlockByHash(block.Hash).Return(block, nil).MaxTimes(1)
		mockChain.EXPECT().BlockHeaderByHash(block.Hash).Return(block.Header, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionsByBlockNumber(block.Number).Return(
			block.Transactions, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionHashesByBlockNumber(block.Number).Return(
			transactionHashes, nil).MaxTimes(1)
	case blockID.IsL1Accepted():
		mockChain.EXPECT().Height().Return(block.Number, nil).MaxTimes(1)
		mockChain.EXPECT().BlockByNumber(block.Number).Return(block, nil).MaxTimes(1)
		mockChain.EXPECT().BlockHeaderByNumber(block.Number).Return(block.Header, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionsByBlockNumber(block.Number).Return(
			block.Transactions, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionHashesByBlockNumber(block.Number).Return(
			transactionHashes, nil).MaxTimes(1)
	default:
		mockChain.EXPECT().BlockByNumber(block.Number).Return(block, nil).MaxTimes(1)
		mockChain.EXPECT().BlockHeaderByNumber(block.Number).Return(block.Header, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionsByBlockNumber(block.Number).Return(
			block.Transactions, nil).MaxTimes(1)
		mockChain.EXPECT().TransactionHashesByBlockNumber(block.Number).Return(
			transactionHashes, nil).MaxTimes(1)
	}
}

func transactionHashesOf(transactions []core.Transaction) []felt.TransactionHash {
	hashes := make([]felt.TransactionHash, len(transactions))
	for i, transaction := range transactions {
		hashes[i] = *transaction.Hash()
	}
	return hashes
}

func TestBlockNumber(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	mockReader := mocks.NewMockReader(mockCtrl)
	handler := rpc.New(mockReader, nil, nil, nil)

	t.Run("empty blockchain", func(t *testing.T) {
		expectedHeight := uint64(0)
		mockReader.EXPECT().Height().Return(expectedHeight, errors.New("empty blockchain"))

		num, err := handler.BlockNumber()
		assert.Equal(t, expectedHeight, num)
		assert.Equal(t, rpccore.ErrNoBlock, err)
	})

	t.Run("blockchain height is 21", func(t *testing.T) {
		expectedHeight := uint64(21)
		mockReader.EXPECT().Height().Return(expectedHeight, nil)

		num, err := handler.BlockNumber()
		require.Nil(t, err)
		assert.Equal(t, expectedHeight, num)
	})
}

func TestBlockHashAndNumber(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	n := &networks.Mainnet
	mockReader := mocks.NewMockReader(mockCtrl)
	handler := rpc.New(mockReader, nil, nil, nil)

	t.Run("empty blockchain", func(t *testing.T) {
		mockReader.EXPECT().HeadsHeader().Return(nil, errors.New("empty blockchain"))

		block, err := handler.BlockHashAndNumber()
		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrNoBlock, err)
	})

	t.Run("blockchain height is 147", func(t *testing.T) {
		client := feeder.NewTestClient(t, n)

		expectedBlock := adaptfeedertest.Block(t, client, 147)

		expectedBlockHashAndNumber := &rpc.BlockHashAndNumber{
			Hash:   expectedBlock.Hash,
			Number: expectedBlock.Number,
		}

		mockReader.EXPECT().HeadsHeader().Return(expectedBlock.Header, nil)

		hashAndNum, rpcErr := handler.BlockHashAndNumber()
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedBlockHashAndNumber, hashAndNum)
	})
}

func TestBlockTransactionCount(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	n := new(networks.Sepolia)
	mockReader := mocks.NewMockReader(mockCtrl)
	logger := log.NewNopZapLogger()
	handler := rpc.New(mockReader, mockSyncReader, nil, logger)

	client := feeder.NewTestClient(t, n)

	latestBlockNumber := uint64(56377)
	latestBlock := adaptfeedertest.Block(t, client, latestBlockNumber)
	latestBlockHash := latestBlock.Hash
	expectedCount := latestBlock.TransactionCount

	t.Run("empty blockchain", func(t *testing.T) {
		mockReader.EXPECT().Height().Return(uint64(0), db.ErrKeyNotFound)
		latest := rpc.BlockIDLatest()
		count, rpcErr := handler.BlockTransactionCount(&latest)
		assert.Equal(t, uint64(0), count)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("non-existent block hash", func(t *testing.T) {
		mockReader.EXPECT().BlockNumberByHash(gomock.Any()).Return(uint64(0), db.ErrKeyNotFound)
		hash := rpc.BlockIDFromHash(felt.NewFromBytes[felt.Felt]([]byte("random")))
		count, rpcErr := handler.BlockTransactionCount(&hash)
		assert.Equal(t, uint64(0), count)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("non-existent pre_confirmed block", func(t *testing.T) {
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
		preConfirmed := rpc.BlockIDPreConfirmed()
		count, rpcErr := handler.BlockTransactionCount(&preConfirmed)
		require.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
		assert.Equal(t, uint64(0), count)
	})

	t.Run("non-existent block number", func(t *testing.T) {
		mockReader.EXPECT().BlockTransactionCountByNumber(gomock.Any()).Return(
			uint64(0),
			db.ErrKeyNotFound,
		)
		number := rpc.BlockIDFromNumber(uint64(328476))
		count, rpcErr := handler.BlockTransactionCount(&number)
		assert.Equal(t, uint64(0), count)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("blockID - latest", func(t *testing.T) {
		mockReader.EXPECT().Height().Return(latestBlockNumber, nil)
		mockReader.EXPECT().BlockTransactionCountByNumber(latestBlockNumber).Return(expectedCount, nil)
		latest := rpc.BlockIDLatest()
		count, rpcErr := handler.BlockTransactionCount(&latest)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - hash", func(t *testing.T) {
		mockReader.EXPECT().BlockNumberByHash(latestBlockHash).Return(latestBlockNumber, nil)
		mockReader.EXPECT().BlockTransactionCountByNumber(latestBlockNumber).Return(expectedCount, nil)
		hash := rpc.BlockIDFromHash(latestBlockHash)
		count, rpcErr := handler.BlockTransactionCount(&hash)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - number", func(t *testing.T) {
		mockReader.EXPECT().BlockTransactionCountByNumber(latestBlockNumber).Return(expectedCount, nil)
		number := rpc.BlockIDFromNumber(latestBlockNumber)
		count, rpcErr := handler.BlockTransactionCount(&number)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - l1_accepted", func(t *testing.T) {
		mockReader.EXPECT().L1Head().Return(
			core.L1Head{
				BlockNumber: latestBlock.Number,
				BlockHash:   latestBlock.Hash,
				StateRoot:   latestBlock.GlobalStateRoot,
			},
			nil,
		)
		mockReader.EXPECT().Height().Return(latestBlock.Number, nil)
		mockReader.EXPECT().BlockTransactionCountByNumber(latestBlockNumber).Return(expectedCount, nil)
		l1AcceptedID := rpc.BlockIDL1Accepted()
		count, rpcErr := handler.BlockTransactionCount(&l1AcceptedID)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - l1_accepted bounded to chain height when L1 is ahead", func(t *testing.T) {
		mockReader.EXPECT().L1Head().Return(
			core.L1Head{
				BlockNumber: latestBlock.Number + 10,
				BlockHash:   latestBlock.Hash,
				StateRoot:   latestBlock.GlobalStateRoot,
			},
			nil,
		)
		mockReader.EXPECT().Height().Return(latestBlock.Number, nil)
		mockReader.EXPECT().BlockTransactionCountByNumber(latestBlockNumber).Return(expectedCount, nil)
		l1AcceptedID := rpc.BlockIDL1Accepted()
		count, rpcErr := handler.BlockTransactionCount(&l1AcceptedID)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - pre_confirmed", func(t *testing.T) {
		latestBlock.Hash = nil
		latestBlock.GlobalStateRoot = nil
		preConfirmed := pending.NewPreConfirmed(latestBlock, nil, nil, "")
		mockSyncReader.EXPECT().RequestPreConfirmedChain().Return(mustNewChain(t, &preConfirmed), nil)

		preConfirmedID := rpc.BlockIDPreConfirmed()
		count, rpcErr := handler.BlockTransactionCount(&preConfirmedID)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})

	t.Run("blockID - pre_confirmed multi-block chain returns tip count", func(t *testing.T) {
		latestBlock.Hash = nil
		latestBlock.GlobalStateRoot = nil
		tipEntry := pending.NewPreConfirmed(latestBlock, nil, nil, "")

		baseHeader := *latestBlock.Header
		baseHeader.Number = latestBlock.Number - 1
		baseHeader.TransactionCount = 0
		baseEntry := pending.PreConfirmed{Block: &core.Block{Header: &baseHeader}}

		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, &baseEntry, &tipEntry), nil)

		preConfirmedID := rpc.BlockIDPreConfirmed()
		count, rpcErr := handler.BlockTransactionCount(&preConfirmedID)
		require.Nil(t, rpcErr)
		assert.Equal(t, expectedCount, count)
	})
}

//nolint:dupl // Shares similar structure with other tests but tests different method
func TestBlockWithTxHashes_ErrorCases(t *testing.T) {
	errTests := map[string]rpc.BlockID{
		"latest":        rpc.BlockIDLatest(),
		"pre_confirmed": rpc.BlockIDPreConfirmed(),
		"hash":          rpc.BlockIDFromHash(new(felt.One[felt.Felt]())),
		"number":        rpc.BlockIDFromNumber(2),
	}

	for description, id := range errTests {
		t.Run(description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			logger := log.NewNopZapLogger()
			n := &networks.Mainnet
			chain := blockchain.New(
				memory.New(),
				n,
				blockchain.WithNewState(statetestutils.UseNewState()),
			)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			handler := rpc.New(chain, mockSyncReader, nil, logger)

			if description == "pre_confirmed" {
				mockSyncReader.EXPECT().
					RequestPreConfirmedChain().
					Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
			}

			block, rpcErr := handler.BlockWithTxHashes(&id)
			assert.Nil(t, block)
			assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
		})
	}

	t.Run("pre_confirmed with no-op synchronizer", func(t *testing.T) {
		chain := blockchain.New(memory.New(), &networks.Mainnet)
		handler := rpc.New(chain, new(junosync.NoopSynchronizer), nil, log.NewNopZapLogger())
		id := rpc.BlockIDPreConfirmed()

		block, rpcErr := handler.BlockWithTxHashes(&id)

		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("l1head failure", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		blockID := rpc.BlockIDFromNumber(777)
		block := &core.Block{
			Header: &core.Header{},
		}

		err := errors.New("l1 failure")
		mockReader.EXPECT().BlockByNumber(blockID.Number()).Return(block, nil)
		mockReader.EXPECT().L1Head().Return(core.L1Head{}, err)

		resp, rpcErr := handler.BlockWithReceipts(&blockID, rpc.ResponseFlags{})
		assert.Nil(t, resp)
		assert.Equal(t, rpccore.ErrInternal.CloneWithData(err.Error()), rpcErr)
	})
}

func TestBlockWithTxHashes(t *testing.T) {
	network := &networks.Sepolia
	client := feeder.NewTestClient(t, network)

	block, commitments, stateUpdate := rpc.GetTestBlockWithCommitments(t, client, 56377)

	testCases := createBlockTestCases(block, commitments, stateUpdate)

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)
			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			handler := rpc.New(mockReader, mockSyncReader, nil, nil)

			setupMockBlockTest(
				t,
				mockReader,
				mockSyncReader,
				tc.block,
				tc.commitments,
				tc.blockID,
				tc.l1Head,
				tc.preConfirmedBase...,
			)

			block, rpcErr := handler.BlockWithTxHashes(tc.blockID)
			require.Nil(t, rpcErr)
			assertBlockWithTxHashes(
				t,
				tc.block,
				tc.blockStatus,
				tc.commitments,
				tc.stateUpdate,
				block,
			)
		})
	}
}

func TestBlockWithTxHashes_TxnsFetchError(t *testing.T) {
	blockNumber := uint64(123)
	header := &core.Header{Number: blockNumber}

	t.Run("TransactionsByBlockNumber returns ErrKeyNotFound", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)
		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		id := rpc.BlockIDFromNumber(blockNumber)
		mockReader.EXPECT().BlockHeaderByNumber(blockNumber).Return(header, nil)
		mockReader.EXPECT().TransactionHashesByBlockNumber(blockNumber).Return(nil, db.ErrKeyNotFound)

		block, rpcErr := handler.BlockWithTxHashes(&id)
		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("TransactionsByBlockNumber returns internal error", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)
		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		id := rpc.BlockIDFromNumber(blockNumber)
		internalErr := errors.New("some internal error")
		mockReader.EXPECT().BlockHeaderByNumber(blockNumber).Return(header, nil)
		mockReader.EXPECT().TransactionHashesByBlockNumber(blockNumber).Return(nil, internalErr)

		block, rpcErr := handler.BlockWithTxHashes(&id)
		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrInternal.CloneWithData(internalErr), rpcErr)
	})
}

//nolint:dupl // Shares similar structure with other tests but tests different method
func TestBlockWithTxs_ErrorCases(t *testing.T) {
	errTests := map[string]rpc.BlockID{
		"latest":        rpc.BlockIDLatest(),
		"pre_confirmed": rpc.BlockIDPreConfirmed(),
		"hash":          rpc.BlockIDFromHash(new(felt.One[felt.Felt]())),
		"number":        rpc.BlockIDFromNumber(1),
	}

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	for description, id := range errTests {
		t.Run(description, func(t *testing.T) {
			logger := log.NewNopZapLogger()
			n := &networks.Mainnet
			chain := blockchain.New(
				memory.New(),
				n,
				blockchain.WithNewState(statetestutils.UseNewState()),
			)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

			handler := rpc.New(chain, mockSyncReader, nil, logger)

			if description == "pre_confirmed" {
				mockSyncReader.EXPECT().
					RequestPreConfirmedChain().
					Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
			}

			block, rpcErr := handler.BlockWithTxs(&id, rpc.ResponseFlags{})
			assert.Nil(t, block)
			assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
		})
	}

	//nolint:dupl // Similar l1head failure test structure across all error test functions
	t.Run("l1head failure", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		blockID := rpc.BlockIDFromNumber(777)
		block := &core.Block{
			Header: &core.Header{},
		}

		err := errors.New("l1 failure")
		mockReader.EXPECT().BlockByNumber(blockID.Number()).Return(block, nil)
		mockReader.EXPECT().L1Head().Return(core.L1Head{}, err)

		resp, rpcErr := handler.BlockWithReceipts(&blockID, rpc.ResponseFlags{})
		assert.Nil(t, resp)
		assert.Equal(t, rpccore.ErrInternal.CloneWithData(err.Error()), rpcErr)
	})
}

//nolint:dupl // Shares similar structure with TestBlockWithReceipts but tests BlockWithTxs
func TestBlockWithTxs(t *testing.T) {
	network := &networks.Mainnet
	client := feeder.NewTestClient(t, network)

	block, commitments, stateUpdate := rpc.GetTestBlockWithCommitments(t, client, 16697)

	testCases := createBlockTestCases(block, commitments, stateUpdate)

	clientSepolia := feeder.NewTestClient(t, &networks.Sepolia)
	blockWithProofFacts, commitmentsPF, stateUpdatePF := rpc.GetTestBlockWithCommitments(
		t,
		clientSepolia,
		4072139,
	)
	testCases = append(
		testCases,
		createBlockResponseFlagsTestCases(
			blockWithProofFacts,
			commitmentsPF,
			stateUpdatePF,
		)...,
	)

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)
			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			handler := rpc.New(mockReader, mockSyncReader, nil, nil)

			setupMockBlockTest(
				t,
				mockReader,
				mockSyncReader,
				tc.block,
				tc.commitments,
				tc.blockID,
				tc.l1Head,
				tc.preConfirmedBase...,
			)

			block, rpcErr := handler.BlockWithTxs(tc.blockID, tc.responseFlags)
			require.Nil(t, rpcErr)
			assertBlockWithTxs(
				t,
				tc.block,
				tc.commitments,
				tc.stateUpdate,
				tc.blockStatus,
				block,
				tc.responseFlags,
			)
		})
	}
}

func TestBlockWithTxs_TxnsFetchError(t *testing.T) {
	blockNumber := uint64(123)
	header := &core.Header{Number: blockNumber}

	t.Run("TransactionsByBlockNumber returns ErrKeyNotFound", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)
		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		id := rpc.BlockIDFromNumber(blockNumber)
		mockReader.EXPECT().BlockHeaderByNumber(blockNumber).Return(header, nil)
		mockReader.EXPECT().TransactionsByBlockNumber(blockNumber).Return(nil, db.ErrKeyNotFound)

		block, rpcErr := handler.BlockWithTxs(&id, rpc.ResponseFlags{})
		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
	})

	t.Run("TransactionsByBlockNumber returns internal error", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)
		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		id := rpc.BlockIDFromNumber(blockNumber)
		internalErr := errors.New("some internal error")
		mockReader.EXPECT().BlockHeaderByNumber(blockNumber).Return(header, nil)
		mockReader.EXPECT().TransactionsByBlockNumber(blockNumber).Return(nil, internalErr)

		block, rpcErr := handler.BlockWithTxs(&id, rpc.ResponseFlags{})
		assert.Nil(t, block)
		assert.Equal(t, rpccore.ErrInternal.CloneWithData(internalErr), rpcErr)
	})
}

//nolint:dupl // Shares similar structure with other tests but tests different method
func TestBlockWithReceipts_ErrorCases(t *testing.T) {
	errTests := map[string]rpc.BlockID{
		"latest":        rpc.BlockIDLatest(),
		"pre_confirmed": rpc.BlockIDPreConfirmed(),
		"hash":          rpc.BlockIDFromHash(new(felt.One[felt.Felt]())),
		"number":        rpc.BlockIDFromNumber(2),
	}

	for description, id := range errTests {
		t.Run(description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)

			logger := log.NewNopZapLogger()
			n := &networks.Mainnet
			chain := blockchain.New(
				memory.New(),
				n,
				blockchain.WithNewState(statetestutils.UseNewState()),
			)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			handler := rpc.New(chain, mockSyncReader, nil, logger)

			if description == "pre_confirmed" {
				mockSyncReader.EXPECT().
					RequestPreConfirmedChain().
					Return(preconfirmed.ChainReader{}, db.ErrKeyNotFound)
			}

			block, rpcErr := handler.BlockWithReceipts(&id, rpc.ResponseFlags{})
			assert.Nil(t, block)
			assert.Equal(t, rpccore.ErrBlockNotFound, rpcErr)
		})
	}

	//nolint:dupl // Similar l1head failure test structure across all error test functions
	t.Run("l1head failure", func(t *testing.T) {
		mockCtrl := gomock.NewController(t)
		t.Cleanup(mockCtrl.Finish)

		mockReader := mocks.NewMockReader(mockCtrl)
		handler := rpc.New(mockReader, nil, nil, nil)

		blockID := rpc.BlockIDFromNumber(777)
		block := &core.Block{
			Header: &core.Header{},
		}

		err := errors.New("l1 failure")
		mockReader.EXPECT().BlockByNumber(blockID.Number()).Return(block, nil)
		mockReader.EXPECT().L1Head().Return(core.L1Head{}, err)

		resp, rpcErr := handler.BlockWithReceipts(&blockID, rpc.ResponseFlags{})
		assert.Nil(t, resp)
		assert.Equal(t, rpccore.ErrInternal.CloneWithData(err.Error()), rpcErr)
	})
}

//nolint:dupl // Shares similar structure with TestBlockWithTxs but tests BlockWithReceipts
func TestBlockWithReceipts(t *testing.T) {
	network := &networks.Mainnet
	client := feeder.NewTestClient(t, network)

	block, commitments, stateUpdate := rpc.GetTestBlockWithCommitments(t, client, 16697)

	testCases := createBlockTestCases(block, commitments, stateUpdate)

	clientSepolia := feeder.NewTestClient(t, &networks.Sepolia)
	blockWithProofFacts, commitmentsPF, stateUpdatePF := rpc.GetTestBlockWithCommitments(
		t,
		clientSepolia,
		4072139,
	)
	testCases = append(
		testCases,
		createBlockResponseFlagsTestCases(
			blockWithProofFacts,
			commitmentsPF,
			stateUpdatePF,
		)...,
	)

	for _, tc := range testCases {
		t.Run(tc.description, func(t *testing.T) {
			mockCtrl := gomock.NewController(t)
			t.Cleanup(mockCtrl.Finish)
			mockReader := mocks.NewMockReader(mockCtrl)
			mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
			handler := rpc.New(mockReader, mockSyncReader, nil, nil)

			setupMockBlockTest(
				t,
				mockReader,
				mockSyncReader,
				tc.block,
				tc.commitments,
				tc.blockID,
				tc.l1Head,
				tc.preConfirmedBase...,
			)

			blockWithReceipts, rpcErr := handler.BlockWithReceipts(tc.blockID, tc.responseFlags)
			require.Nil(t, rpcErr)
			assertBlockWithReceipts(
				t,
				tc.block,
				tc.blockStatus,
				tc.commitments,
				tc.stateUpdate,
				blockWithReceipts,
				tc.responseFlags,
			)
		})
	}
}

func TestRpcBlockAdaptation(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	n := new(networks.Sepolia)
	mockReader := mocks.NewMockReader(mockCtrl)
	handler := rpc.New(mockReader, nil, nil, nil)

	client := feeder.NewTestClient(t, n)
	latestBlockNumber := uint64(56378)

	t.Run("default sequencer address", func(t *testing.T) {
		block, commitments, _ := rpc.GetTestBlockWithCommitments(
			t,
			client,
			latestBlockNumber,
		)

		block.Header.SequencerAddress = nil
		mockReader.EXPECT().HeadsHeader().Return(block.Header, nil).Times(2)
		mockReader.EXPECT().TransactionsByBlockNumber(block.Number).Return(
			block.Transactions, nil)
		mockReader.EXPECT().TransactionHashesByBlockNumber(block.Number).Return(
			transactionHashesOf(block.Transactions), nil)
		mockReader.EXPECT().L1Head().Return(core.L1Head{}, db.ErrKeyNotFound).Times(2)
		mockReader.EXPECT().BlockCommitmentsByNumber(block.Number).Return(commitments, nil).Times(2)

		blockID := rpc.BlockIDLatest()
		actual, rpcErr := handler.BlockWithTxs(&blockID, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.Equal(t, new(felt.Zero[felt.Address]()), actual.BlockHeader.SequencerAddress)

		blockWithTxHashes, rpcErr := handler.BlockWithTxHashes(&blockID)
		require.Nil(t, rpcErr)
		require.Equal(t, new(felt.Zero[felt.Address]()), blockWithTxHashes.BlockHeader.SequencerAddress)
	})
}

func TestBlockWithTxsV013(t *testing.T) {
	network := new(networks.SepoliaIntegration)
	blockNumber := uint64(16350)
	client := feeder.NewTestClient(t, network)
	block, commitments, stateUpdate := rpc.GetTestBlockWithCommitments(t, client, blockNumber)

	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)
	mockReader := mocks.NewMockReader(mockCtrl)

	mockReader.EXPECT().BlockHeaderByNumber(blockNumber).Return(block.Header, nil)
	mockReader.EXPECT().TransactionsByBlockNumber(blockNumber).Return(block.Transactions, nil)
	mockReader.EXPECT().L1Head().Return(core.L1Head{}, nil)
	mockReader.EXPECT().BlockCommitmentsByNumber(blockNumber).Return(commitments, nil)

	handler := rpc.New(mockReader, nil, nil, nil)

	tx, ok := block.Transactions[0].(*core.InvokeTransaction)
	require.True(t, ok)

	blockID := rpc.BlockIDFromNumber(blockNumber)
	got, rpcErr := handler.BlockWithTxs(&blockID, rpc.ResponseFlags{})
	require.Nil(t, rpcErr)
	got.Transactions = got.Transactions[:1]

	stateDiffLength := stateUpdate.StateDiff.Length()
	require.Equal(t, &rpc.BlockWithTxs{
		BlockHeader: rpc.BlockHeader{
			Hash:            block.Hash,
			StarknetVersion: block.ProtocolVersion,
			NewRoot:         block.GlobalStateRoot,
			Number:          &block.Number,
			ParentHash:      block.ParentHash,
			L1DAMode:        rpc.Blob,
			L1GasPrice: rpc.ResourcePrice{
				InFri: felt.NewUnsafeFromString[felt.Felt]("0x17882b6aa74"),
				InWei: felt.NewUnsafeFromString[felt.Felt]("0x3b9aca10"),
			},
			L1DataGasPrice: rpc.ResourcePrice{
				InFri: felt.NewUnsafeFromString[felt.Felt]("0x2cc6d7f596e1"),
				InWei: felt.NewUnsafeFromString[felt.Felt]("0x716a8f6dd"),
			},
			SequencerAddress: block.SequencerAddress,
			Timestamp:        block.Timestamp,
			L2GasPrice: rpc.ResourcePrice{
				InFri: new(felt.One[felt.Felt]()),
				InWei: new(felt.One[felt.Felt]()),
			},
			TransactionCommitment: (*felt.Hash)(nilToZero(commitments.TransactionCommitment)),
			EventCommitment:       (*felt.Hash)(nilToZero(commitments.EventCommitment)),
			ReceiptCommitment:     (*felt.Hash)(nilToZero(commitments.ReceiptCommitment)),
			StateDiffCommitment:   (*felt.Hash)(nilToZero(commitments.StateDiffCommitment)),
			StateDiffLength:       &stateDiffLength,
			TransactionCount:      &block.TransactionCount,
			EventCount:            &block.EventCount,
		},
		Status: rpc.BlockAcceptedL2,
		Transactions: []rpc.Transaction{
			{
				Hash:               tx.Hash(),
				Type:               rpc.TxnInvoke,
				Version:            (*felt.Felt)(tx.Version),
				Nonce:              tx.Nonce,
				MaxFee:             tx.MaxFee,
				ContractAddress:    tx.ContractAddress,
				SenderAddress:      tx.SenderAddress,
				Signature:          &tx.TransactionSignature,
				CallData:           &tx.CallData,
				EntryPointSelector: tx.EntryPointSelector,
				ResourceBounds: &rpc.ResourceBoundsMap{
					L1Gas: rpc.ResourceBounds{
						MaxAmount: felt.NewFromUint64[felt.Felt](
							tx.ResourceBounds[core.ResourceL1Gas].MaxAmount,
						),
						MaxPricePerUnit: tx.ResourceBounds[core.ResourceL1Gas].MaxPricePerUnit,
					},
					L2Gas: rpc.ResourceBounds{
						MaxAmount: felt.NewFromUint64[felt.Felt](
							tx.ResourceBounds[core.ResourceL2Gas].MaxAmount,
						),
						MaxPricePerUnit: tx.ResourceBounds[core.ResourceL2Gas].MaxPricePerUnit,
					},
					L1DataGas: rpc.ResourceBounds{
						MaxAmount:       new(felt.Zero[felt.Felt]()),
						MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
					},
				},
				Tip:                   felt.NewFromUint64[felt.Felt](tx.Tip),
				PaymasterData:         &tx.PaymasterData,
				AccountDeploymentData: &tx.AccountDeploymentData,
				NonceDAMode:           new(rpc.DataAvailabilityMode(tx.NonceDAMode)),
				FeeDAMode:             new(rpc.DataAvailabilityMode(tx.FeeDAMode)),
			},
		},
	}, got)
}

func nilToZero[K any](f *felt.Typed[K]) *felt.Typed[K] {
	if f == nil {
		return new(felt.Zero[felt.Typed[K]]())
	}
	return f
}

func nilToOne[K any](f *felt.Typed[K]) *felt.Typed[K] {
	if f == nil {
		return new(felt.One[felt.Typed[K]]())
	}
	return f
}

func TestBlockWithTxsWithResponseFlags(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	network := &networks.Sepolia
	client := feeder.NewTestClient(t, network)

	block := adaptfeedertest.Block(t, client, 4072139)
	require.NotNil(t, block)
	require.Greater(t, len(block.Transactions), 0)

	// Count invoke v3 transactions with proof_facts and total invoke v3 transactions
	var invokeV3WithProofFactsCount int
	var invokeV3Count int
	for _, tx := range block.Transactions {
		if invokeTx, ok := tx.(*core.InvokeTransaction); ok {
			invokeV3Count++
			if invokeTx.ProofFacts != nil {
				invokeV3WithProofFactsCount++
			}
		}
	}
	require.Greater(
		t,
		invokeV3Count,
		0,
		"Block should contain at least one invoke v3 transaction",
	)
	require.Equal(
		t,
		invokeV3Count,
		invokeV3WithProofFactsCount,
		"All invoke v3 transactions should have proof_facts set when flag is included",
	)

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

	blockID := rpc.BlockIDFromNumber(block.Header.Number)
	mockReader.EXPECT().BlockHeaderByNumber(block.Header.Number).Return(block.Header, nil).AnyTimes()
	mockReader.EXPECT().TransactionsByBlockNumber(
		block.Header.Number,
	).Return(block.Transactions, nil).AnyTimes()
	mockReader.EXPECT().Network().Return(network).AnyTimes()
	mockReader.EXPECT().L1Head().Return(core.L1Head{}, nil).AnyTimes()

	mockReader.EXPECT().BlockCommitmentsByNumber(block.Header.Number).Return(&core.BlockCommitments{
		TransactionCommitment: new(felt.Zero[felt.Felt]()),
		EventCommitment:       new(felt.Zero[felt.Felt]()),
		ReceiptCommitment:     new(felt.Zero[felt.Felt]()),
		StateDiffCommitment:   new(felt.Zero[felt.Felt]()),
	}, nil).AnyTimes()

	handler := rpc.New(mockReader, mockSyncReader, nil, log.NewNopZapLogger())

	t.Run("WithResponseFlag", func(t *testing.T) {
		responseFlags := rpc.ResponseFlags{IncludeProofFacts: true}
		blockWithTxs, rpcErr := handler.BlockWithTxs(&blockID, responseFlags)
		require.Nil(t, rpcErr)
		require.NotNil(t, blockWithTxs)

		// Verify total number of transactions is the same
		require.Equal(t, len(block.Transactions), len(blockWithTxs.Transactions))

		// Count transactions with proof_facts in response
		var txsWithProofFactsCount int
		for _, tx := range blockWithTxs.Transactions {
			if tx.ProofFacts != nil {
				txsWithProofFactsCount++
			}
		}

		// Verify number of transactions with proof_facts matches expected
		require.Equal(
			t,
			invokeV3Count,
			txsWithProofFactsCount,
			"All invoke v3 transactions should have proof_facts set when flag is included",
		)
	})

	t.Run("WithoutResponseFlag", func(t *testing.T) {
		blockWithTxs, rpcErr := handler.BlockWithTxs(&blockID, rpc.ResponseFlags{})
		require.Nil(t, rpcErr)
		require.NotNil(t, blockWithTxs)

		// Verify total number of transactions is the same
		require.Equal(t, len(block.Transactions), len(blockWithTxs.Transactions))

		// Verify no transactions have proof_facts when flag is not set
		for _, tx := range blockWithTxs.Transactions {
			require.Nil(t, tx.ProofFacts, "proof_facts should not be included when flag is not set")
		}
	})
}

func TestBlockWithReceiptsWithResponseFlags(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	network := &networks.Sepolia
	client := feeder.NewTestClient(t, network)

	block := adaptfeedertest.Block(t, client, 4072139)
	require.NotNil(t, block)
	require.Greater(t, len(block.Transactions), 0)
	require.Equal(
		t,
		len(block.Transactions),
		len(block.Receipts),
		"Block should have receipts for all transactions",
	)

	// Count invoke v3 transactions
	var invokeV3Count int
	for _, tx := range block.Transactions {
		if _, ok := tx.(*core.InvokeTransaction); ok {
			invokeV3Count++
		}
	}
	require.Greater(
		t,
		invokeV3Count,
		0,
		"Block should contain at least one invoke v3 transaction")

	// Count all transactions
	totalTxCount := len(block.Transactions)

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)

	blockID := rpc.BlockIDFromNumber(block.Header.Number)
	mockReader.EXPECT().BlockByNumber(block.Header.Number).Return(block, nil).AnyTimes()
	mockReader.EXPECT().Network().Return(network).AnyTimes()
	mockReader.EXPECT().L1Head().Return(core.L1Head{}, nil).AnyTimes()

	mockReader.EXPECT().BlockCommitmentsByNumber(block.Header.Number).Return(&core.BlockCommitments{
		TransactionCommitment: new(felt.Zero[felt.Felt]()),
		EventCommitment:       new(felt.Zero[felt.Felt]()),
		ReceiptCommitment:     new(felt.Zero[felt.Felt]()),
		StateDiffCommitment:   new(felt.Zero[felt.Felt]()),
	}, nil).AnyTimes()

	handler := rpc.New(mockReader, mockSyncReader, nil, log.NewNopZapLogger())

	t.Run("WithResponseFlag", func(t *testing.T) {
		responseFlags := rpc.ResponseFlags{IncludeProofFacts: true}
		blockWithReceipts, rpcErr := handler.BlockWithReceipts(&blockID, responseFlags)
		require.Nil(t, rpcErr)
		require.NotNil(t, blockWithReceipts)

		// Verify total number of transactions is the same
		require.Equal(t, totalTxCount, len(blockWithReceipts.Transactions))

		// Count transactions with proof_facts in response
		var txsWithProofFactsCount int
		for _, txWithReceipt := range blockWithReceipts.Transactions {
			if txWithReceipt.Transaction.ProofFacts != nil {
				txsWithProofFactsCount++
			}
		}

		// Verify number of transactions with proof_facts matches expected
		require.Equal(
			t,
			invokeV3Count,
			txsWithProofFactsCount,
			"All invoke v3 transactions should have proof_facts set when flag is included",
		)
	})

	t.Run("WithoutResponseFlag", func(t *testing.T) {
		t.Run("WithoutResponseFlag", func(t *testing.T) {
			blockWithReceipts, rpcErr := handler.BlockWithReceipts(&blockID, rpc.ResponseFlags{})
			require.Nil(t, rpcErr)
			require.NotNil(t, blockWithReceipts)

			// Verify total number of transactions is the same
			require.Equal(t, len(block.Transactions), len(blockWithReceipts.Transactions))

			// Verify no transactions have proof_facts when flag is not set
			for _, tx := range blockWithReceipts.Transactions {
				require.Nil(
					t,
					tx.Transaction.ProofFacts,
					"proof_facts should not be included when flag is not set",
				)
			}
		})
	})
}

func TestL1DAModeJSON(t *testing.T) {
	tests := []struct {
		mode rpc.L1DAMode
		data string
	}{
		{rpc.Blob, `"BLOB"`},
		{rpc.Calldata, `"CALLDATA"`},
	}

	for _, test := range tests {
		t.Run(test.data, func(t *testing.T) {
			data, err := json.Marshal(test.mode)
			require.NoError(t, err)
			assert.Equal(t, test.data, string(data))

			var decoded rpc.L1DAMode
			require.NoError(t, json.Unmarshal(data, &decoded))
			assert.Equal(t, test.mode, decoded)
		})
	}

	t.Run("unknown", func(t *testing.T) {
		var decoded rpc.L1DAMode
		err := json.Unmarshal([]byte(`"VOLATILE"`), &decoded)
		require.ErrorContains(t, err, `unknown L1DAMode "VOLATILE"`)
	})
}
