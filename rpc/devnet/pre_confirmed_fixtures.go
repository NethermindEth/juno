package devnet

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/starknet"
	"github.com/stretchr/testify/require"
)

// PreConfirmedSource serves pending updates supplied by the test.
type PreConfirmedSource struct {
	Number  uint64
	Latest  starknet.PreConfirmedUpdate
	Blocks  map[uint64]starknet.PreConfirmedBlock
	Classes map[felt.ClassHash]core.ClassDefinition
}

func (s *PreConfirmedSource) PreConfirmedBlockLatest(
	_ context.Context, _ string, _ uint64,
) (starknet.PreConfirmedUpdate, uint64, error) {
	return s.Latest, s.Number, nil
}

func (s *PreConfirmedSource) PreConfirmedBlockByNumber(
	_ context.Context, number uint64, _ string, _ uint64,
) (starknet.PreConfirmedUpdate, error) {
	block, ok := s.Blocks[number]
	if !ok {
		return nil, fmt.Errorf("missing fixture block %d", number)
	}
	return block, nil
}

func (s *PreConfirmedSource) Class(
	_ context.Context, hash *felt.ClassHash,
) (core.ClassDefinition, error) {
	if class, ok := s.Classes[*hash]; ok {
		return class, nil
	}
	return nil, fmt.Errorf("unexpected fixture class request for %s", hash)
}

// FixturePreConfirmedBlock wraps a transaction and its diff in a feeder block.
func FixturePreConfirmedBlock(
	identifier string, tx *starknet.Transaction, diff *starknet.StateDiff,
) starknet.PreConfirmedBlock {
	gasPrice := &starknet.GasPrice{
		PriceInWei: new(felt.One[felt.Felt]()), PriceInFri: new(felt.One[felt.Felt]()),
	}
	return starknet.PreConfirmedBlock{
		BlockIdentifier: identifier,
		Transactions:    []starknet.Transaction{*tx},
		Receipts: []*starknet.TransactionReceipt{{
			TransactionHash: tx.Hash, ExecutionStatus: starknet.Succeeded,
		}},
		TransactionStateDiffs: []*starknet.StateDiff{diff},
		Status:                "PRE_CONFIRMED", Timestamp: 1, Version: core.Ver0_14_0.String(),
		SequencerAddress: new(felt.One[felt.Address]()),
		L1GasPrice:       gasPrice, L1DataGasPrice: gasPrice, L2GasPrice: gasPrice,
		L1DAMode: starknet.Calldata,
	}
}

// FixtureInvoke returns a feeder transaction for tests that do not replay it in the VM.
func FixtureInvoke(hash uint64) *starknet.Transaction {
	return &starknet.Transaction{
		Hash: felt.NewFromUint64[felt.TransactionHash](hash), Type: starknet.TxnInvoke,
		Version:  felt.NewFromUint64[felt.TransactionVersion](1),
		CallData: new([]felt.Felt), Signature: new([]felt.Felt),
	}
}

// FeederInvoke returns the feeder representation of a devnet invoke transaction.
func (tx Transaction) FeederInvoke(t testing.TB) *starknet.Transaction {
	t.Helper()
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(tx.String()), &fields))

	// The feeder uses numeric data availability modes and upper-case resource names.
	fields["nonce_data_availability_mode"] = json.RawMessage("0")
	fields["fee_data_availability_mode"] = json.RawMessage("0")
	var bounds map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(fields["resource_bounds"], &bounds))
	feederBounds := make(map[string]json.RawMessage, len(bounds))
	for name, bound := range bounds {
		feederBounds[strings.ToUpper(name)] = bound
	}
	encodedBounds, err := json.Marshal(feederBounds)
	require.NoError(t, err)
	fields["resource_bounds"] = encodedBounds

	encoded, err := json.Marshal(fields)
	require.NoError(t, err)
	var result starknet.Transaction
	require.NoError(t, json.Unmarshal(encoded, &result))
	result.Hash = &tx.Hash
	return &result
}

// JSONParams encodes parameters for a devnet RPC request.
func JSONParams(t testing.TB, fields map[string]any) string {
	t.Helper()
	data, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(data)
}

// PreConfirmedReadFixture imports four updates for state-read tests.
type PreConfirmedReadFixture struct {
	*PreConfirmedNode
	Account      *felt.Address
	Contract     *felt.Address
	InitialClass *felt.ClassHash
	TipClass     *felt.ClassHash

	source  *PreConfirmedSource
	base    starknet.PreConfirmedBlock
	updates []starknet.PreConfirmedUpdate
}

// NewPreConfirmedReadFixture builds a confirmed Sepolia head and scripts the pending updates.
func NewPreConfirmedReadFixture(t testing.TB, version Version) *PreConfirmedReadFixture {
	t.Helper()
	const confirmedBlocks = 5
	source := &PreConfirmedSource{Number: confirmedBlocks}
	node := NewSepoliaWithPreConfirmed(t, version, confirmedBlocks, source)
	account := felt.NewUnsafeFromString[felt.Address](
		"0x43abaa073c768ebf039c0c4f46db9acc39e9ec165690418060a652aab39e7d8",
	)
	address := felt.NewUnsafeFromString[felt.Address]("0xabc")
	baseClass := felt.NewUnsafeFromString[felt.ClassHash](
		"0x5c478ee27f2112411f86f207605b2e2c58cdb647bac0df27f660ef2252359c6",
	)
	tipClass := felt.NewUnsafeFromString[felt.ClassHash](
		"0xd0e183745e9dae3e4e78a8ffedcce0903fc4900beace4e0abf192d4c202da3",
	)

	type storageEntry = struct {
		Key   *felt.Felt `json:"key"`
		Value *felt.Felt `json:"value"`
	}
	type classChange = struct {
		Address   *felt.Address   `json:"address"`
		ClassHash *felt.ClassHash `json:"class_hash"`
	}
	stateDiff := func(nonce, value uint64) *starknet.StateDiff {
		return &starknet.StateDiff{
			Nonces: map[felt.Address]*felt.Felt{*account: felt.NewFromUint64[felt.Felt](nonce)},
			StorageDiffs: map[felt.Address][]storageEntry{
				*address: {{Key: new(felt.One[felt.Felt]()), Value: felt.NewFromUint64[felt.Felt](value)}},
			},
		}
	}

	type fixtureValues struct{ nonce, storage, hash uint64 }
	firstValues := fixtureValues{nonce: 12, storage: 1, hash: 100}
	deltaValues := fixtureValues{nonce: 13, storage: 2, hash: 101}
	replacementValues := fixtureValues{nonce: 14, storage: 3, hash: 102}
	tipValues := fixtureValues{nonce: 15, storage: 4, hash: 103}

	first := stateDiff(firstValues.nonce, firstValues.storage)
	first.DeployedContracts = []classChange{{address, baseClass}}
	delta := FixturePreConfirmedBlock(
		"first", FixtureInvoke(deltaValues.hash), stateDiff(deltaValues.nonce, deltaValues.storage),
	)
	replacement := stateDiff(replacementValues.nonce, replacementValues.storage)
	replacement.DeployedContracts = []classChange{{address, baseClass}}
	const retainedValue = 7
	replacement.StorageDiffs[*address] = append(replacement.StorageDiffs[*address], storageEntry{
		Key: felt.NewFromUint64[felt.Felt](2), Value: felt.NewFromUint64[felt.Felt](retainedValue),
	})
	base := FixturePreConfirmedBlock("replacement", FixtureInvoke(replacementValues.hash), replacement)
	tip := stateDiff(tipValues.nonce, tipValues.storage)
	tip.ReplacedClasses = []classChange{{address, tipClass}}

	return &PreConfirmedReadFixture{
		PreConfirmedNode: node, Account: account, Contract: address,
		InitialClass: baseClass, TipClass: tipClass, source: source, base: base,
		updates: []starknet.PreConfirmedUpdate{
			FixturePreConfirmedBlock("first", FixtureInvoke(firstValues.hash), first),
			starknet.PreConfirmedDeltaUpdate{
				BlockIdentifier: delta.BlockIdentifier, Transactions: delta.Transactions,
				Receipts: delta.Receipts, TransactionStateDiffs: delta.TransactionStateDiffs,
			},
			base,
			FixturePreConfirmedBlock("tip", FixtureInvoke(tipValues.hash), tip),
		},
	}
}

// Advance applies the next fixture update: full block, delta, replacement, then new tip.
func (f *PreConfirmedReadFixture) Advance(t testing.TB) {
	t.Helper()
	require.NotEmpty(t, f.updates)
	if len(f.updates) == 1 {
		f.source.Blocks = map[uint64]starknet.PreConfirmedBlock{f.source.Number: f.base}
		f.source.Number++
	}
	f.source.Latest = f.updates[0]
	f.updates = f.updates[1:]
	f.PollPreConfirmed(t)
}

// NewPendingInvokeFixture returns a devnet and an invoke valid at its pending nonce.
func NewPendingInvokeFixture(t testing.TB, version Version) (*Devnet, Transaction) {
	t.Helper()
	node := New(t, version)
	sender := node.Account(t, "0x101")
	const recipientAddress = 0x105
	const pendingAmount = 100
	const nextAmount = 10
	recipient := felt.FromUint64[felt.Address](recipientAddress)
	node.Submit(t, sender.InvokeV3(t, 0, TransferSTRK(&recipient, pendingAmount)))
	node.ExecutePendingTransactions(t)
	return node, sender.InvokeV3(t, 1, TransferSTRK(&recipient, nextAmount))
}
