package core_test

import (
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/NethermindEth/juno/adapters/adaptfeeder/adaptfeedertest"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/utils/cbor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseBlockVersion_version13_1_1(t *testing.T) {
	ver, err := core.ParseBlockVersion("0.13.1.1")
	require.NoError(t, err)

	customSemverGreater := ver.GreaterThan(semver.MustParse("0.13.1"))
	assert.False(t, customSemverGreater)
}

func TestTransactionEncoding(t *testing.T) {
	tests := []struct {
		name string
		tx   core.Transaction
	}{
		{
			name: "Declare Transaction",
			tx: &core.DeclareTransaction{
				TransactionHash: felt.NewFromUint64[felt.TransactionHash](1),
				ClassHash:       felt.NewFromUint64[felt.ClassHash](2),
				SenderAddress:   felt.NewFromUint64[felt.Address](3),
				MaxFee:          felt.NewFromUint64[felt.Felt](4),
				TransactionSignature: []felt.Felt{
					felt.FromUint64[felt.Felt](5),
					felt.FromUint64[felt.Felt](6),
				},
				Nonce:   felt.NewFromUint64[felt.Felt](7),
				Version: felt.NewFromUint64[felt.TransactionVersion](8),
			},
		},
		{
			name: "Deploy Transaction",
			tx: &core.DeployTransaction{
				TransactionHash:     felt.NewFromUint64[felt.TransactionHash](1),
				ContractAddressSalt: felt.NewFromUint64[felt.Felt](2),
				ContractAddress:     felt.NewFromUint64[felt.Address](3),
				ClassHash:           felt.NewFromUint64[felt.ClassHash](4),
				ConstructorCallData: []felt.Felt{
					felt.FromUint64[felt.Felt](5),
					felt.FromUint64[felt.Felt](6),
				},
				Version: felt.NewFromUint64[felt.TransactionVersion](7),
			},
		},
		{
			name: "Invoke Transaction",
			tx: &core.InvokeTransaction{
				TransactionHash: felt.NewFromUint64[felt.TransactionHash](1),
				CallData: []felt.Felt{
					felt.FromUint64[felt.Felt](2),
					felt.FromUint64[felt.Felt](3),
				},
				TransactionSignature: []felt.Felt{
					felt.FromUint64[felt.Felt](4),
					felt.FromUint64[felt.Felt](5),
				},
				MaxFee:             felt.NewFromUint64[felt.Felt](6),
				ContractAddress:    felt.NewFromUint64[felt.Address](7),
				Version:            felt.NewFromUint64[felt.TransactionVersion](8),
				EntryPointSelector: felt.NewFromUint64[felt.Felt](9),
				Nonce:              felt.NewFromUint64[felt.Felt](10),
			},
		},
		{
			name: "Deploy Account Transaction",
			tx: &core.DeployAccountTransaction{
				DeployTransaction: core.DeployTransaction{
					TransactionHash:     felt.NewFromUint64[felt.TransactionHash](1),
					ContractAddressSalt: felt.NewFromUint64[felt.Felt](2),
					ContractAddress:     felt.NewFromUint64[felt.Address](3),
					ClassHash:           felt.NewFromUint64[felt.ClassHash](4),
					ConstructorCallData: []felt.Felt{
						felt.FromUint64[felt.Felt](5),
						felt.FromUint64[felt.Felt](6),
					},
					Version: felt.NewFromUint64[felt.TransactionVersion](7),
				},
				MaxFee: felt.NewFromUint64[felt.Felt](8),
				TransactionSignature: []felt.Felt{
					felt.FromUint64[felt.Felt](9),
					felt.FromUint64[felt.Felt](10),
				},
				Nonce: felt.NewFromUint64[felt.Felt](11),
			},
		},
		{
			name: "L1 Handler Transaction",
			tx: &core.L1HandlerTransaction{
				TransactionHash:    felt.NewFromUint64[felt.TransactionHash](1),
				ContractAddress:    felt.NewFromUint64[felt.Address](2),
				EntryPointSelector: felt.NewFromUint64[felt.Felt](3),
				Nonce:              felt.NewFromUint64[felt.Felt](4),
				CallData: []felt.Felt{
					felt.FromUint64[felt.Felt](5),
					felt.FromUint64[felt.Felt](6),
				},
				Version: felt.NewFromUint64[felt.TransactionVersion](7),
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkTransactionSymmetry(t, test.tx)
		})
	}
}

func checkTransactionSymmetry(t *testing.T, input core.Transaction) {
	t.Helper()

	data, err := cbor.Marshal(input)
	require.NoError(t, err)

	var txn core.Transaction
	require.NoError(t, cbor.Unmarshal(data, &txn))

	switch v := txn.(type) {
	case *core.DeclareTransaction:
		assert.Equal(t, input, v)
	case *core.DeployTransaction:
		assert.Equal(t, input, v)
	case *core.InvokeTransaction:
		assert.Equal(t, input, v)
	case *core.DeployAccountTransaction:
		assert.Equal(t, input, v)
	case *core.L1HandlerTransaction:
		assert.Equal(t, input, v)
	default:
		assert.Fail(t, "not a transaction")
	}
}

func TestVerifyTransactionHash(t *testing.T) {
	client := feeder.NewTestClient(t, &networks.Mainnet)

	txn0 := adaptfeedertest.Block(t, client, 16697).Transactions[22]
	txn1 := adaptfeedertest.Block(t, client, 11434).Transactions[37]
	txn2 := adaptfeedertest.Block(t, client, 11437).Transactions[91]
	txn3 := adaptfeedertest.Block(t, client, 11439).Transactions[97]
	txn4 := adaptfeedertest.Block(t, client, 16730).Transactions[251]

	t.Run("contains bad transaction", func(t *testing.T) {
		badTxn0 := new(core.DeclareTransaction)
		*badTxn0 = *txn0.(*core.DeclareTransaction)
		badTxn0.Version = felt.NewFromUint64[felt.TransactionVersion](18)

		badTxn1 := new(core.L1HandlerTransaction)
		*badTxn1 = *txn3.(*core.L1HandlerTransaction)
		badTxn1.TransactionHash = felt.NewUnsafeFromString[felt.TransactionHash]("0xab")

		tests := map[felt.TransactionHash]struct {
			name    string
			wantErr error
			txn     core.Transaction
		}{
			*badTxn0.Hash(): {
				name:    "Declare - error if transaction hash calculation failed",
				wantErr: fmt.Errorf("cannot calculate transaction hash of Transaction %v, reason: %w", badTxn0.Hash().String(), errors.New("invalid Transaction (type: *core.DeclareTransaction) version: 0x12")),
				txn:     badTxn0,
			},
			*badTxn1.Hash(): {
				name:    "Deploy - error if transaction hashes don't match",
				wantErr: fmt.Errorf("cannot verify transaction hash of Transaction %v", badTxn1.Hash().String()),
				txn:     badTxn1,
			},
			*txn2.Hash(): {
				name:    "DeployAccount - no error if transaction hashes match",
				wantErr: nil,
				txn:     txn2,
			},
		}

		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				tErr := core.VerifyTransactions([]core.Transaction{test.txn}, &networks.Mainnet, "99.99.99")
				require.Equal(t, test.wantErr, tErr)
			})
		}
	})

	t.Run("does not contain bad transaction(s)", func(t *testing.T) {
		txns := []core.Transaction{txn0, txn1, txn2, txn3, txn4}
		assert.NoError(t, core.VerifyTransactions(txns, &networks.Mainnet, "99.99.99"))
	})
}

func TestTransactionV3Hash(t *testing.T) {
	network := networks.Sepolia
	client := feeder.NewTestClient(t, &network)

	tests := map[string]struct {
		tx   func(t *testing.T) core.Transaction
		want felt.TransactionHash
	}{
		"invoke": {
			// https://alpha-sepolia.starknet.io/feeder_gateway/get_block?blockNumber=567941, transaction 0
			tx: func(t *testing.T) core.Transaction {
				tx := adaptfeedertest.Block(t, client, 567941).Transactions[0]
				invoke, ok := tx.(*core.InvokeTransaction)
				require.True(t, ok)
				invoke.TransactionHash = nil
				return invoke
			},
			want: felt.UnsafeFromString[felt.TransactionHash](
				"0x76b52e17bc09064bd986ead34263e6305ef3cecfb3ae9e19b86bf4f1a1a20ea",
			),
		},
		// https://alpha-sepolia.starknet.io/feeder_gateway/get_block?blockNumber=570000, transaction 6
		"declare": {
			tx: func(t *testing.T) core.Transaction {
				tx := adaptfeedertest.Block(t, client, 570000).Transactions[6]
				declare, ok := tx.(*core.DeclareTransaction)
				require.True(t, ok)
				declare.TransactionHash = nil
				return declare
			},
			want: felt.UnsafeFromString[felt.TransactionHash](
				"0x30c852c522274765e1d681bc8a84ce7c41118370ef2ba7d18a427ed29f5b155",
			),
		},
		// https://alpha-sepolia.starknet.io/feeder_gateway/get_block?blockNumber=571531, transaction 6
		"deployAccount": {
			tx: func(t *testing.T) core.Transaction {
				tx := adaptfeedertest.Block(t, client, 571531).Transactions[6]
				deployAccount, ok := tx.(*core.DeployAccountTransaction)
				require.True(t, ok)
				deployAccount.TransactionHash = nil
				return deployAccount
			},
			want: felt.UnsafeFromString[felt.TransactionHash](
				"0x32413f8cee053089d6d7026a72e4108262ca3cfe868dd9159bc1dd160aec975",
			),
		},
	}

	for description, test := range tests {
		t.Run(description, func(t *testing.T) {
			got, err := core.TransactionHash(test.tx(t), &network)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

// BenchmarkTransactionV3Hash measures the Poseidon-based v3 invoke transaction hash.
func BenchmarkTransactionV3Hash(b *testing.B) {
	network := networks.Sepolia
	client := feeder.NewTestClient(b, &network)

	tx := adaptfeedertest.Block(b, client, 567941).Transactions[0]
	invoke, ok := tx.(*core.InvokeTransaction)
	require.True(b, ok)
	invoke.TransactionHash = nil

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		_, err := core.TransactionHash(invoke, &network)
		require.NoError(b, err)
	}
}

func TestTransactionVersion(t *testing.T) {
	v := felt.NewUnsafeFromString[felt.TransactionVersion]("0x100000000000000000000000000000002")

	assert.True(t, core.TransactionVersionHasQueryBit(v))
	assert.True(t, core.TransactionVersionIs(v, 2))
	assert.False(t, core.TransactionVersionIs(v, 1))
	assert.False(t, core.TransactionVersionIs(v, 0))

	withoutQBit := core.TransactionVersionWithoutQueryBit(v)
	assert.False(t, core.TransactionVersionHasQueryBit(&withoutQBit))
	assert.True(t, core.TransactionVersionIs(&withoutQBit, 2))
	assert.False(t, core.TransactionVersionIs(&withoutQBit, 1))
	assert.False(t, core.TransactionVersionIs(&withoutQBit, 0))
}

func TestMessageHash(t *testing.T) {
	tests := []struct {
		expected string
		tx       *core.L1HandlerTransaction
	}{
		{
			expected: "f3507cad1b674c2b2f26a0a51cc8abebe96ad7a8a9cd1aa54b00fddee776e4cf",
			tx: &core.L1HandlerTransaction{
				ContractAddress: felt.NewUnsafeFromString[felt.Address](
					"0x073314940630fd6dcda0d772d4c972c4e0a9946bef9dabf4ef84eda8ef542b82",
				),
				EntryPointSelector: felt.NewUnsafeFromString[felt.Felt]("0x02d757788a8d8d6f21d1cd40bce38a8222d70654214e96ff95d8086e684fbee5"),
				Nonce:              felt.NewUnsafeFromString[felt.Felt]("0xbf0dd"),
				CallData: []felt.Felt{
					felt.UnsafeFromString[felt.Felt]("0xc3511006c04ef1d78af4c8e0e74ec18a6e64ff9e"),
					felt.UnsafeFromString[felt.Felt](
						"0x3efc988748484820f1c157fb48e218d39cadc07a662482d3875d37445b3c082",
					),
					felt.UnsafeFromString[felt.Felt]("0x11c37937e08000"),
					felt.UnsafeFromString[felt.Felt]("0x0"),
				},
			},
		},
		{
			expected: "546479edde51ea965cfa77ecde8d749d198e54e4ec71e4b543866dbe837d8a26",
			tx: &core.L1HandlerTransaction{
				ContractAddress: felt.NewUnsafeFromString[felt.Address](
					"0x078466c2444176f0be70650b3d1f520e19a095ca5fa6ff124ddc49f27a30bdac",
				),
				EntryPointSelector: felt.NewUnsafeFromString[felt.Felt]("0xe3f5e9e1456ffa52a3fbc7e8c296631d4cc2120c0be1e2829301c0d8fa026b"),
				CallData: []felt.Felt{
					felt.UnsafeFromString[felt.Felt]("0xeaea1710a78bd93bf022fda3e95100dc12973b1b"),
					felt.UnsafeFromString[felt.Felt]("0x8c1e1e5b47980d214965f3bd8ea34c413e120ae4"),
					felt.UnsafeFromString[felt.Felt]("0x1"),
				},
			},
		},
	}

	for _, test := range tests {
		assert.Equal(t, test.expected, hex.EncodeToString(test.tx.MessageHash()))
	}
}

func TestDeclareV0TransactionHash(t *testing.T) {
	network := networks.Goerli
	client := feeder.NewTestClient(t, &network)

	b := adaptfeedertest.Block(t, client, 231579)

	decTx, ok := b.Transactions[30].(*core.DeclareTransaction)
	require.True(t, ok)

	expectedHash := decTx.Hash()

	decTx.TransactionHash = nil

	got, err := core.TransactionHash(decTx, &network)
	require.NoError(t, err)
	assert.Equal(t, *expectedHash, got)
}

func TestContractAddress(t *testing.T) {
	tests := []struct {
		callerAddress       *felt.Address
		classHash           *felt.ClassHash
		salt                *felt.Felt
		constructorCallData []felt.Felt
		want                *felt.Address
	}{
		{
			// https://alpha-mainnet.starknet.io/feeder_gateway/get_transaction?transactionHash=0x6486c6303dba2f364c684a2e9609211c5b8e417e767f37b527cda51e776e6f0
			callerAddress: felt.NewUnsafeFromString[felt.Address](
				"0x0000000000000000000000000000000000000000",
			),
			classHash: felt.NewUnsafeFromString[felt.ClassHash](
				"0x46f844ea1a3b3668f81d38b5c1bd55e816e0373802aefe732138628f0133486",
			),
			salt: felt.NewUnsafeFromString[felt.Felt](
				"0x74dc2fe193daf1abd8241b63329c1123214842b96ad7fd003d25512598a956b",
			),
			constructorCallData: []felt.Felt{
				felt.UnsafeFromString[felt.Felt](
					"0x6d706cfbac9b8262d601c38251c5fbe0497c3a96cc91a92b08d91b61d9e70c4",
				),
				felt.UnsafeFromString[felt.Felt](
					"0x79dc0da7c54b95f10aa182ad0a46400db63156920adb65eca2654c0945a463",
				),
				felt.UnsafeFromString[felt.Felt]("0x2"),
				felt.UnsafeFromString[felt.Felt](
					"0x6658165b4984816ab189568637bedec5aa0a18305909c7f5726e4a16e3afef6",
				),
				felt.UnsafeFromString[felt.Felt](
					"0x6b648b36b074a91eee55730f5f5e075ec19c0a8f9ffb0903cefeee93b6ff328",
				),
			},
			want: felt.NewUnsafeFromString[felt.Address](
				"0x3ec215c6c9028ff671b46a2a9814970ea23ed3c4bcc3838c6d1dcbf395263c3",
			),
		},
	}

	for _, tt := range tests {
		t.Run("Address", func(t *testing.T) {
			address := core.ContractAddress(tt.callerAddress, tt.classHash, tt.salt, tt.constructorCallData)
			if !address.Equal(tt.want) {
				t.Errorf("wrong address: got %s, want %s", address.String(), tt.want.String())
			}
		})
	}
}
