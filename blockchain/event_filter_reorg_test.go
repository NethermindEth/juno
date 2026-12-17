package blockchain_test

import (
	"testing"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/stretchr/testify/require"
)

func reorgTestHeader(num uint64, parent *felt.Felt) *core.Header {
	zero := func() *felt.Felt { return new(felt.Felt) }
	return &core.Header{
		ParentHash:       parent,
		Number:           num,
		Timestamp:        num + 1,
		SequencerAddress: new(felt.Address),
		L1GasPriceETH:    zero(),
		L1GasPriceSTRK:   zero(),
		L1DataGasPrice:   &core.GasPrice{PriceInFri: zero(), PriceInWei: zero()},
		L2GasPrice:       &core.GasPrice{PriceInFri: zero(), PriceInWei: zero()},
		L1DAMode:         core.Calldata,
		ProtocolVersion:  core.Ver0_14_0.String(),
	}
}

func reorgTestFinaliseBlock(
	t *testing.T,
	chain *blockchain.Blockchain,
	num uint64,
	parent *felt.Felt,
	emitter *felt.Address,
	key *felt.Felt,
	salt uint64,
) *felt.Felt {
	t.Helper()
	block := &core.Block{
		Header:       reorgTestHeader(num, parent),
		Transactions: []core.Transaction{},
		Receipts:     []*core.TransactionReceipt{},
	}
	if emitter != nil {
		txHash := felt.FromUint64[felt.TransactionHash](0x1000 + salt)
		block.Transactions = []core.Transaction{&core.InvokeTransaction{
			TransactionHash: &txHash,
			Version:         new(felt.TransactionVersion).SetUint64(1),
			SenderAddress:   emitter,
			MaxFee:          new(felt.Felt),
			Nonce:           new(felt.Felt),
		}}
		block.Receipts = []*core.TransactionReceipt{{
			TransactionHash: &txHash,
			Fee:             new(felt.Felt),
			Events:          []*core.Event{{From: emitter, Keys: felt.Slice[felt.Felt]{*key}}},
		}}
	}
	block.TransactionCount = uint64(len(block.Transactions))
	block.EventCount = uint64(len(block.Receipts))
	sd := core.EmptyStateDiff()
	su := &core.StateUpdate{OldRoot: new(felt.StateRootHash), StateDiff: &sd}
	require.NoError(t, chain.Finalise(block, su, nil, nil, core.EventsBloom(block.Receipts)))
	return block.Hash
}

func reorgTestStoreNext(t *testing.T, chain *blockchain.Blockchain) error {
	t.Helper()
	head, err := chain.HeadsHeader()
	require.NoError(t, err)
	num := head.Number + 1
	hdr := reorgTestHeader(num, head.Hash)
	hdr.Hash = felt.NewFromUint64[felt.Felt](0xdead0000 + num)
	block := &core.Block{
		Header:       hdr,
		Transactions: []core.Transaction{},
		Receipts:     []*core.TransactionReceipt{},
	}
	sd := core.EmptyStateDiff()
	su := &core.StateUpdate{
		BlockHash: hdr.Hash,
		OldRoot:   new(felt.StateRootHash),
		NewRoot:   new(felt.StateRootHash),
		StateDiff: &sd,
	}
	return chain.Store(block, &core.BlockCommitments{}, su, nil, core.EventsBloom(block.Receipts))
}

func reorgTestCountEvents(
	t *testing.T,
	chain *blockchain.Blockchain,
	addr felt.Address,
	key felt.Felt,
	to uint64,
) int {
	t.Helper()
	f, err := chain.EventFilter([]felt.Address{addr}, [][]felt.Felt{{key}},
		func() (blockchain.PreConfirmedReader, error) { return nil, nil })
	require.NoError(t, err)
	defer f.Close()
	require.NoError(t, f.SetRangeEndBlockByNumber(blockchain.EventFilterFrom, 0))
	require.NoError(t, f.SetRangeEndBlockByNumber(blockchain.EventFilterTo, to))
	evs, _, err := f.Events(nil, 1000)
	require.NoError(t, err)
	return len(evs)
}

func reorgTestMustHeadHash(t *testing.T, chain *blockchain.Blockchain) *felt.Felt {
	t.Helper()
	h, err := chain.HeadsHeader()
	require.NoError(t, err)
	return h.Hash
}

func TestRevertAcrossBloomWindow_SyncContinuesAfterRestart(t *testing.T) {
	last := core.NumBlocksPerFilter - 1
	database := memory.New()
	chain := blockchain.New(database, &networks.Integration)
	parent := new(felt.Felt)
	for n := uint64(0); n <= last+1; n++ {
		parent = reorgTestFinaliseBlock(t, chain, n, parent, nil, nil, 0)
	}

	// Simulate `juno db revert` or an unclean restart after reverting across
	// the window boundary (no WriteRunningEventFilter snapshot written).
	require.NoError(t, chain.RevertHead())
	require.NoError(t, chain.RevertHead())

	restarted := blockchain.New(database, &networks.Integration)
	require.NoError(t, reorgTestStoreNext(t, restarted))
	require.NoError(t, reorgTestStoreNext(t, restarted))
}

func TestGetEvents_ReplacementBlockAfterReorg(t *testing.T) {
	database := memory.New()
	network := &networks.Integration
	chain := blockchain.New(database, network)

	addrA := felt.FromUint64[felt.Address](0xa)
	keyA := felt.FromUint64[felt.Felt](0xaa)
	addrB := felt.FromUint64[felt.Address](0xb)
	keyB := felt.FromUint64[felt.Felt](0xbb)
	last := core.NumBlocksPerFilter - 1

	parent := new(felt.Felt)
	for n := uint64(0); n < last; n++ {
		parent = reorgTestFinaliseBlock(t, chain, n, parent, nil, nil, 0)
	}
	parentOfLast := parent
	reorgTestFinaliseBlock(t, chain, last, parentOfLast, &addrA, &keyA, 1)
	reorgTestFinaliseBlock(t, chain, last+1, reorgTestMustHeadHash(t, chain), nil, nil, 0)

	// Populate AggregatedBloomFilterCache for [0, last] while last+1 is head.
	require.Equal(t, 1, reorgTestCountEvents(t, chain, addrA, keyA, last+1))

	// Reorg across the window boundary and replace block `last`.
	require.NoError(t, chain.RevertHead())
	require.NoError(t, chain.RevertHead())
	reorgTestFinaliseBlock(t, chain, last, parentOfLast, &addrB, &keyB, 2)
	reorgTestFinaliseBlock(t, chain, last+1, reorgTestMustHeadHash(t, chain), nil, nil, 0)

	require.Equal(t, 1, reorgTestCountEvents(t, chain, addrB, keyB, last+1))
	require.Equal(t, 0, reorgTestCountEvents(t, chain, addrA, keyA, last+1))
}
