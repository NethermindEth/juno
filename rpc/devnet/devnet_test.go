package devnet_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const version = devnet.Version0_10

func classHashAt(t *testing.T, node *devnet.Node, address *felt.Address) felt.ClassHash {
	t.Helper()
	var classHash felt.ClassHash
	node.MustCall(t, "starknet_getClassHashAt",
		fmt.Sprintf(`{"block_id":"latest","contract_address":%q}`, address.String()), &classHash)
	return classHash
}

type blockHeader struct {
	BlockNumber uint64 `json:"block_number"`
	BlockHash   string `json:"block_hash"`
	L1GasPrice  struct {
		PriceInFri string `json:"price_in_fri"`
	} `json:"l1_gas_price"`
	L2GasPrice struct {
		PriceInFri string `json:"price_in_fri"`
	} `json:"l2_gas_price"`
	L1DataGasPrice struct {
		PriceInFri string `json:"price_in_fri"`
	} `json:"l1_data_gas_price"`
}

func getBlock(t *testing.T, node *devnet.Node, blockID string) blockHeader {
	t.Helper()
	var header blockHeader
	node.MustCall(t, "starknet_getBlockWithTxHashes", `{"block_id":`+blockID+`}`, &header)
	return header
}

func TestNew(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, version)

	latest := getBlock(t, node.Node, `"latest"`)
	assert.Equal(t, uint64(1), latest.BlockNumber)
	assert.Equal(t, "0x1", latest.L1GasPrice.PriceInFri)
	assert.Equal(t, "0x1", latest.L2GasPrice.PriceInFri)
	assert.Equal(t, "0x1", latest.L1DataGasPrice.PriceInFri)
	assert.Equal(t, uint64(2), getBlock(t, node.Node, `"pre_confirmed"`).BlockNumber)

	// genesis_prefund_accounts.json mints this amount of STRK to 0x101, and no STRK to 0x102.
	funded := node.Account(t, "0x101")
	fundedBalance := node.STRKBalance(t, `"latest"`, &funded.Address)
	assert.Equal(t, "0x66bc75e2d63100000", fundedBalance.String())
	unfundedBalance := node.STRKBalance(t, `"latest"`, &node.Account(t, "0x102").Address)
	assert.True(t, unfundedBalance.IsZero())

	assert.Equal(t, devnet.AccountClassHash, classHashAt(t, node.Node, &funded.Address))
	assert.Equal(t, devnet.L1HandlerClassHash, classHashAt(t, node.Node, &devnet.L1HandlerAddress))
}

func TestNewServesTheVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		version devnet.Version
		prefix  string
	}{
		{version: devnet.Version0_9, prefix: "0.9."},
		{version: devnet.Version0_10, prefix: "0.10."},
	}
	for _, test := range tests {
		t.Run(string(test.version), func(t *testing.T) {
			t.Parallel()
			node := devnet.New(t, test.version)
			var specVersion string
			node.MustCall(t, "starknet_specVersion", `[]`, &specVersion)
			assert.Truef(t, strings.HasPrefix(specVersion, test.prefix), "spec version %s", specVersion)

			// Submit sends the transaction through the server of the version.
			recipient := felt.FromUint64[felt.Address](0x105)
			transfer := node.Account(t, "0x101").InvokeV3(t, 0, devnet.TransferSTRK(&recipient, 1000))
			node.Submit(t, transfer)
			node.MakeBlock(t)
			node.ActualFee(t, &transfer.Hash)
		})
	}
}

func TestMakeBlock(t *testing.T) {
	t.Parallel()

	t.Run("a transfer pays its fee to the sequencer", func(t *testing.T) {
		t.Parallel()
		node := devnet.New(t, version)
		sender := node.Account(t, "0x101")
		recipient := felt.FromUint64[felt.Address](0x105)
		amount := felt.FromUint64[felt.Felt](1000)
		senderBefore := node.STRKBalance(t, `"latest"`, &sender.Address)
		sequencerBefore := node.STRKBalance(t, `"latest"`, &devnet.SequencerAddress)

		transfer := sender.InvokeV3(t, 0, devnet.TransferSTRK(&recipient, amount.Uint64()))
		node.Submit(t, transfer)
		header := node.MakeBlock(t)
		assert.Equal(t, uint64(2), header.Number)
		assert.Equal(t, uint64(1), header.TransactionCount)

		fee := node.ActualFee(t, &transfer.Hash)
		assert.False(t, fee.IsZero())
		senderAfter := node.STRKBalance(t, `"latest"`, &sender.Address)
		spent := new(felt.Felt).Sub(&senderBefore, &senderAfter)
		assert.Equal(t, new(felt.Felt).Add(&amount, &fee), spent)
		assert.Equal(t, amount, node.STRKBalance(t, `"latest"`, &recipient))
		sequencerAfter := node.STRKBalance(t, `"latest"`, &devnet.SequencerAddress)
		assert.Equal(t, &fee, new(felt.Felt).Sub(&sequencerAfter, &sequencerBefore))

		var nonce felt.Felt
		node.MustCall(t, "starknet_getNonce",
			fmt.Sprintf(`{"block_id":"latest","contract_address":%q}`, sender.Address.String()), &nonce)
		assert.Equal(t, felt.FromUint64[felt.Felt](1), nonce)
	})

	t.Run("a new account deploys itself", func(t *testing.T) {
		t.Parallel()
		node := devnet.New(t, version)
		account := node.NewAccount(t)
		funder := node.Account(t, "0x101")
		node.Submit(t, funder.InvokeV3(t, 0, devnet.TransferSTRK(&account.Address, 1e15)))
		node.MakeBlock(t)

		deploy := account.DeployAccountV3(t)
		node.Submit(t, deploy)
		node.MakeBlock(t)
		node.ActualFee(t, &deploy.Hash)
		assert.Equal(t, devnet.AccountClassHash, classHashAt(t, node.Node, &account.Address))
	})

	t.Run("each devnet has its own chain", func(t *testing.T) {
		t.Parallel()
		first := devnet.New(t, version)
		second := devnet.New(t, version)
		recipient := felt.FromUint64[felt.Address](0x105)

		first.Submit(t, first.Account(t, "0x101").InvokeV3(t, 0, devnet.TransferSTRK(&recipient, 1000)))
		first.MakeBlock(t)

		assert.Equal(t, uint64(2), getBlock(t, first.Node, `"latest"`).BlockNumber)
		assert.Equal(t, uint64(1), getBlock(t, second.Node, `"latest"`).BlockNumber)
		secondBalance := second.STRKBalance(t, `"latest"`, &recipient)
		assert.True(t, secondBalance.IsZero())
	})
}

func TestNewSepolia(t *testing.T) {
	t.Parallel()

	t.Run("the node holds the fixture blocks", func(t *testing.T) {
		t.Parallel()
		sepolia := devnet.NewSepolia(t, version, 4)
		latest := getBlock(t, sepolia, `"latest"`)
		assert.Equal(t, uint64(3), latest.BlockNumber)
		// The hash of Sepolia block 3, from clients/feeder/testdata/sepolia/block/3.json.
		const block3Hash = "0x37644818236ee05b7e3b180bed64ea70ee3dd1553ca334a5c2a290ee276f380"
		assert.Equal(t, block3Hash, latest.BlockHash)
	})

	t.Run("a node with no blocks", func(t *testing.T) {
		t.Parallel()
		response := devnet.NewSepolia(t, version, 0).Call(t, "starknet_blockNumber", `[]`)
		require.JSONEq(t, `{"code":32,"message":"There are no blocks"}`, string(response.Error))
	})
}

func TestExecutePendingTransactions(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, version)
	sender := node.Account(t, "0x101")
	recipient := felt.FromUint64[felt.Address](0x105)
	parent := getBlock(t, node.Node, `"latest"`).BlockNumber
	first := sender.InvokeV3(t, 0, devnet.TransferSTRK(&recipient, 100))
	second := sender.InvokeV3(t, 1, devnet.TransferSTRK(&recipient, 200))

	node.Submit(t, first)
	node.ExecutePendingTransactions(t)
	node.Submit(t, second)
	node.ExecutePendingTransactions(t)
	node.ExecutePendingTransactions(t)

	assert.Equal(t, parent, getBlock(t, node.Node, `"latest"`).BlockNumber)
	confirmedBalance := node.STRKBalance(t, `"latest"`, &recipient)
	assert.True(t, confirmedBalance.IsZero())
	assert.Equal(t, felt.FromUint64[felt.Felt](300),
		node.STRKBalance(t, `"pre_confirmed"`, &recipient))

	finalised := node.MakeBlock(t)
	assert.Equal(t, parent+1, finalised.Number)
	assert.Equal(t, uint64(2), finalised.TransactionCount)
	assert.Equal(t, felt.FromUint64[felt.Felt](300),
		node.STRKBalance(t, `"latest"`, &recipient))
	var empty struct {
		Transactions []felt.TransactionHash `json:"transactions"`
	}
	node.MustCall(t, "starknet_getBlockWithTxHashes", `{"block_id":"pre_confirmed"}`, &empty)
	assert.Empty(t, empty.Transactions)
}
