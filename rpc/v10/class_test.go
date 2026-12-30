package rpcv10_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/NethermindEth/juno/adapters/adaptfeeder"
	"github.com/NethermindEth/juno/adapters/sn2core"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/state"
	"github.com/NethermindEth/juno/rpc/devnet"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/starknet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassAndClassAt(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, rpcVersion)
	sierra, err := sn2core.AdaptSierraClass(devnet.GenesisAccountClass(t), nil)
	require.NoError(t, err)
	gateway := adaptfeeder.New(feeder.NewTestClient(t, &networks.Sepolia))
	cairo0, err := gateway.Class(t.Context(), &devnet.L1HandlerClassHash)
	require.NoError(t, err)

	tests := []struct {
		name    string
		address felt.Address
		hash    felt.ClassHash
		check   func(*testing.T, json.RawMessage)
	}{
		{
			name: "Sierra", address: node.Account(t, "0x101").Address, hash: devnet.AccountClassHash,
			check: func(t *testing.T, raw json.RawMessage) {
				t.Helper()
				var class rpc.Class
				require.NoError(t, json.Unmarshal(raw, &class))
				assertEqualSierraClass(t, sierra, &class)
			},
		},
		{
			name: "Cairo 0", address: devnet.L1HandlerAddress, hash: devnet.L1HandlerClassHash,
			check: func(t *testing.T, raw json.RawMessage) {
				t.Helper()
				var result struct {
					rpc.Class
					ABI json.RawMessage `json:"abi"`
				}
				require.NoError(t, json.Unmarshal(raw, &result))
				result.Class.Abi = result.ABI
				assertEqualDeprecatedCairoClass(t, cairo0.(*core.DeprecatedCairoClass), &result.Class)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			address := fmt.Sprintf(`{"block_id":"latest","contract_address":%q}`, test.address.String())
			var hash felt.ClassHash
			node.MustCall(t, "starknet_getClassHashAt", address, &hash)
			require.Equal(t, test.hash, hash)

			params := fmt.Sprintf(`{"block_id":"latest","class_hash":%q}`, hash.String())
			var byHash, byAddress json.RawMessage
			node.MustCall(t, "starknet_getClass", params, &byHash)
			test.check(t, byHash)
			node.MustCall(t, "starknet_getClassAt", address, &byAddress)
			assert.JSONEq(t, string(byHash), string(byAddress))
		})
	}
}

func TestClassLookupErrors(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, rpcVersion)
	empty := devnet.NewSepolia(t, rpcVersion, 0)
	sepolia := devnet.NewSepolia(t, rpcVersion, 4)

	for _, test := range []struct {
		name, method, params, want string
		node                       *devnet.Node
	}{
		{
			name: "empty chain", method: "starknet_getClass", node: empty,
			params: `{"block_id":"latest","class_hash":"0x0"}`,
			want:   `{"code":24,"message":"Block not found"}`,
		},
		{
			name: "missing class hash", method: "starknet_getClass", node: node.Node,
			params: `{"block_id":"latest","class_hash":"0x0"}`,
			want:   `{"code":28,"message":"Class hash not found"}`,
		},
		{
			name: "missing contract", method: "starknet_getClassAt", node: node.Node,
			params: `{"block_id":"latest","contract_address":"0xdead"}`,
			want:   `{"code":20,"message":"Contract not found"}`,
		},
		{
			// The Sepolia block 3 fixture deploys this address but has no class file for it.
			name: "contract with missing class", method: "starknet_getClassAt", node: sepolia,
			params: `{"block_id":"latest",` +
				`"contract_address":"0x23be95f90bf41685e18a4356e57b0cfdc1da22bf382ead8b64108353915c1e5"}`,
			want: `{"code":20,"message":"Contract not found"}`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			response := test.node.Call(t, test.method, test.params)
			require.Empty(t, response.Result)
			assert.JSONEq(t, test.want, string(response.Error))
		})
	}

	for _, address := range state.SystemContracts {
		params := fmt.Sprintf(`{"block_id":"latest","contract_address":%q}`, address.String())
		response := node.Call(t, "starknet_getClassAt", params)
		require.Empty(t, response.Result)
		assert.JSONEq(t, `{"code":20,"message":"Contract not found"}`, string(response.Error))
	}
}

func TestClassAtPreConfirmed(t *testing.T) {
	t.Parallel()

	gateway := adaptfeeder.New(feeder.NewTestClient(t, &networks.Integration))
	classHash := felt.NewUnsafeFromString[felt.ClassHash](
		"0x1cd2edfb485241c4403254d550de0a097fa76743cd30696f714a491a454bad5",
	)
	definition, err := gateway.Class(t.Context(), classHash)
	require.NoError(t, err)
	sierra, ok := definition.(*core.SierraClass)
	require.True(t, ok)
	require.NotNil(t, sierra.Compiled)

	address := felt.NewFromUint64[felt.Address](0xabc)
	diff := new(starknet.StateDiff)
	diff.DeclaredClasses = append(diff.DeclaredClasses, struct {
		ClassHash         *felt.SierraClassHash `json:"class_hash"`
		CompiledClassHash *felt.CasmClassHash   `json:"compiled_class_hash"`
	}{(*felt.SierraClassHash)(classHash), new(sierra.Compiled.Hash(core.HashVersionV1))})
	diff.DeployedContracts = append(diff.DeployedContracts, struct {
		Address   *felt.Address   `json:"address"`
		ClassHash *felt.ClassHash `json:"class_hash"`
	}{address, classHash})

	// A tip one block ahead makes the poller backfill the declaration and fetch its definition.
	const confirmedBlocks = 5
	source := &devnet.PreConfirmedSource{
		Number: confirmedBlocks + 1,
		Latest: devnet.FixturePreConfirmedBlock(
			"tip", devnet.FixtureInvoke(102), new(starknet.StateDiff),
		),
		Blocks: map[uint64]starknet.PreConfirmedBlock{
			confirmedBlocks: devnet.FixturePreConfirmedBlock("base", devnet.FixtureInvoke(101), diff),
		},
		Classes: map[felt.ClassHash]core.ClassDefinition{*classHash: sierra},
	}
	node := devnet.NewSepoliaWithPreConfirmed(t, rpcVersion, confirmedBlocks, source)
	node.PollPreConfirmed(t)

	latest := devnet.JSONParams(t, map[string]any{"block_id": "latest", "contract_address": address})
	response := node.Call(t, "starknet_getClassAt", latest)
	require.Empty(t, response.Result)
	assert.JSONEq(t, `{"code":20,"message":"Contract not found"}`, string(response.Error))

	pending := devnet.JSONParams(t, map[string]any{
		"block_id": "pre_confirmed", "contract_address": address,
	})
	var class rpc.Class
	node.MustCall(t, "starknet_getClassAt", pending, &class)
	assertEqualSierraClass(t, sierra, &class)
}

func TestClassHashAtPreConfirmed(t *testing.T) {
	t.Parallel()
	fixture := devnet.NewPreConfirmedReadFixture(t, rpcVersion)
	for _, update := range []struct {
		name  string
		class *felt.ClassHash
	}{
		{"first block", fixture.InitialClass},
		{"delta", fixture.InitialClass},
		{"replacement", fixture.InitialClass},
		{"new tip", fixture.TipClass},
	} {
		fixture.Advance(t)
		pending := devnet.JSONParams(t, map[string]any{
			"block_id": "pre_confirmed", "contract_address": fixture.Contract.String(),
		})
		var classHash felt.ClassHash
		fixture.MustCall(t, "starknet_getClassHashAt", pending, &classHash)
		assert.Equal(t, *update.class, classHash, update.name)
	}
	params := devnet.JSONParams(t, map[string]any{
		"block_id": "latest", "contract_address": fixture.Contract.String(),
	})
	response := fixture.Call(t, "starknet_getClassHashAt", params)
	require.Empty(t, response.Result)
	assert.JSONEq(t, `{"code":20,"message":"Contract not found"}`, string(response.Error))
}

func assertEqualDeprecatedCairoClass(
	t *testing.T,
	deprecatedCairoClass *core.DeprecatedCairoClass,
	class *rpc.Class,
) {
	assert.Equal(t, deprecatedCairoClass.Program, class.Program)
	assert.JSONEq(t, string(deprecatedCairoClass.Abi), string(class.Abi.(json.RawMessage)))

	require.Equal(t, len(deprecatedCairoClass.L1Handlers), len(class.EntryPoints.L1Handler))
	for idx := range deprecatedCairoClass.L1Handlers {
		assert.Nil(t, class.EntryPoints.L1Handler[idx].Index)
		assert.Equal(
			t,
			deprecatedCairoClass.L1Handlers[idx].Offset,
			class.EntryPoints.L1Handler[idx].Offset,
		)
		assert.Equal(
			t,
			deprecatedCairoClass.L1Handlers[idx].Selector,
			class.EntryPoints.L1Handler[idx].Selector,
		)
	}

	require.Equal(t, len(deprecatedCairoClass.Constructors), len(class.EntryPoints.Constructor))
	for idx := range deprecatedCairoClass.Constructors {
		assert.Nil(t, class.EntryPoints.Constructor[idx].Index)
		assert.Equal(
			t,
			deprecatedCairoClass.Constructors[idx].Offset,
			class.EntryPoints.Constructor[idx].Offset,
		)
		assert.Equal(
			t,
			deprecatedCairoClass.Constructors[idx].Selector,
			class.EntryPoints.Constructor[idx].Selector,
		)
	}

	require.Equal(t, len(deprecatedCairoClass.Externals), len(class.EntryPoints.External))
	for idx := range deprecatedCairoClass.Externals {
		assert.Nil(t, class.EntryPoints.External[idx].Index)
		assert.Equal(
			t,
			deprecatedCairoClass.Externals[idx].Offset,
			class.EntryPoints.External[idx].Offset,
		)
		assert.Equal(
			t,
			deprecatedCairoClass.Externals[idx].Selector,
			class.EntryPoints.External[idx].Selector,
		)
	}
}

func assertEqualSierraClass(t *testing.T, sierraClass *core.SierraClass, class *rpc.Class) {
	assert.Equal(t, sierraClass.Program, class.SierraProgram)
	assert.Equal(t, sierraClass.Abi, class.Abi.(string))
	assert.Equal(t, sierraClass.SemanticVersion, class.ContractClassVersion)

	require.Equal(t, len(sierraClass.EntryPoints.L1Handler), len(class.EntryPoints.L1Handler))
	for idx := range sierraClass.EntryPoints.L1Handler {
		assert.Nil(t, class.EntryPoints.L1Handler[idx].Offset)
		assert.Equal(
			t,
			sierraClass.EntryPoints.L1Handler[idx].Index,
			*class.EntryPoints.L1Handler[idx].Index,
		)
		assert.Equal(
			t,
			sierraClass.EntryPoints.L1Handler[idx].Selector,
			class.EntryPoints.L1Handler[idx].Selector,
		)
	}

	require.Equal(t, len(sierraClass.EntryPoints.Constructor), len(class.EntryPoints.Constructor))
	for idx := range sierraClass.EntryPoints.Constructor {
		assert.Nil(t, class.EntryPoints.Constructor[idx].Offset)
		assert.Equal(
			t,
			sierraClass.EntryPoints.Constructor[idx].Index,
			*class.EntryPoints.Constructor[idx].Index,
		)
		assert.Equal(
			t,
			sierraClass.EntryPoints.Constructor[idx].Selector,
			class.EntryPoints.Constructor[idx].Selector,
		)
	}

	require.Equal(t, len(sierraClass.EntryPoints.External), len(class.EntryPoints.External))
	for idx := range sierraClass.EntryPoints.External {
		assert.Nil(t, class.EntryPoints.External[idx].Offset)
		assert.Equal(
			t,
			sierraClass.EntryPoints.External[idx].Index,
			*class.EntryPoints.External[idx].Index,
		)
		assert.Equal(
			t,
			sierraClass.EntryPoints.External[idx].Selector,
			class.EntryPoints.External[idx].Selector,
		)
	}
}
