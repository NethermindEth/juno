package rpcv10_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/devnet"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/starknet"
	"github.com/NethermindEth/juno/starknet/compiler"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCompiledCasm(t *testing.T) {
	t.Parallel()
	node := devnet.New(t, rpcVersion)

	t.Run("Sierra class", func(t *testing.T) {
		t.Parallel()
		expected, err := compiler.NewUnsafe().Compile(t.Context(), devnet.GenesisAccountClass(t))
		require.NoError(t, err)

		var got rpc.CompiledCasmResponse
		params := fmt.Sprintf(`{"class_hash":%q}`, devnet.AccountClassHash.String())
		node.MustCall(t, "starknet_getCompiledCasm", params, &got)
		assert.Equal(t, expected.Prime, got.Prime)
		assert.Equal(t, expected.CompilerVersion, got.CompilerVersion)
		assert.Equal(t, expected.Bytecode, []felt.Felt(got.Bytecode))
		assert.JSONEq(t, string(expected.Hints), string(got.Hints))
		for _, group := range []struct {
			name string
			want []starknet.CompiledEntryPoint
			got  []rpc.EntryPoint
		}{
			{"constructor", expected.EntryPoints.Constructor, got.EntryPointsByType.Constructor},
			{"external", expected.EntryPoints.External, got.EntryPointsByType.External},
			{"L1 handler", expected.EntryPoints.L1Handler, got.EntryPointsByType.L1Handler},
		} {
			require.Len(t, group.got, len(group.want), group.name)
			for i, want := range group.want {
				assert.Equal(t, want.Offset, group.got[i].Offset, group.name)
				assert.Equal(t, *want.Selector, group.got[i].Selector, group.name)
				assert.Equal(t, want.Builtins, group.got[i].Builtins, group.name)
			}
		}
	})

	for _, test := range []struct {
		name string
		hash felt.ClassHash
	}{
		{"unknown class", felt.Zero[felt.ClassHash]()},
		{"Cairo 0 class", devnet.L1HandlerClassHash},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			params := fmt.Sprintf(`{"class_hash":%q}`, test.hash.String())
			response := node.Call(t, "starknet_getCompiledCasm", params)
			require.Empty(t, response.Result)
			assert.JSONEq(t, `{"code":28,"message":"Class hash not found"}`, string(response.Error))
		})
	}
}

func TestCompiledCasmDatabaseFailure(t *testing.T) {
	t.Parallel()
	ctrl := gomock.NewController(t)
	reader := mocks.NewMockReader(ctrl)
	handler := rpc.New(reader, nil, nil, nil)
	headError := errors.New("reading head state")
	reader.EXPECT().HeadState().Return(nil, nil, headError)

	result, rpcErr := handler.CompiledCasm(new(felt.Zero[felt.ClassHash]()))
	require.NotNil(t, rpcErr)
	assert.Equal(t, jsonrpc.InternalError, rpcErr.Code)
	assert.Zero(t, result)
}
