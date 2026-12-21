package rpcv10_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/NethermindEth/juno/adapters/adaptfeeder"
	"github.com/NethermindEth/juno/blockchain/networks"
	clientFeeder "github.com/NethermindEth/juno/clients/feeder"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestCompiledCasm(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	rd := mocks.NewMockReader(mockCtrl)
	handler := rpc.New(rd, nil, nil, nil)

	t.Run("db failure", func(t *testing.T) {
		rd.EXPECT().HeadState().Return(nil, nil, fmt.Errorf("error"))
		resp, err := handler.CompiledCasm(felt.NewUnsafeFromString[felt.ClassHash]("0x000"))
		require.Equal(t, jsonrpc.InternalError, err.Code)
		require.Zero(t, resp)
	})
	t.Run("class doesn't exist", func(t *testing.T) {
		classHash := felt.NewUnsafeFromString[felt.ClassHash]("0x111")

		mockState := mocks.NewMockStateReader(mockCtrl)
		mockState.EXPECT().Class(classHash).Return(nil, db.ErrKeyNotFound)
		rd.EXPECT().HeadState().Return(mockState, nopCloser, nil)

		resp, err := handler.CompiledCasm(classHash)
		require.Equal(t, rpccore.ErrClassHashNotFound, err)
		require.Zero(t, resp)
	})
	t.Run("deprecated cairo", func(t *testing.T) {
		classHash := felt.NewUnsafeFromString[felt.ClassHash](
			"0x5f18f9cdc05da87f04e8e7685bd346fc029f977167d5b1b2b59f69a7dacbfc8",
		)

		cl := clientFeeder.NewTestClient(t, &networks.Sepolia)
		fd := adaptfeeder.New(cl)

		class, err := fd.Class(t.Context(), classHash)
		require.NoError(t, err)

		mockState := mocks.NewMockStateReader(mockCtrl)
		mockState.EXPECT().Class(classHash).Return(&core.DeclaredClassDefinition{Class: class}, nil)
		rd.EXPECT().HeadState().Return(mockState, nopCloser, nil)

		resp, rpcErr := handler.CompiledCasm(classHash)
		require.Equal(t, rpccore.ErrClassHashNotFound, rpcErr)
		require.Zero(t, resp)
	})

	t.Run("cairo", func(t *testing.T) {
		classHash := felt.NewUnsafeFromString[felt.ClassHash]("0x222")

		// Create a compiled class with test data
		casm := core.CasmClass{
			CompilerVersion: "1.0.0",
			Prime:           big.NewInt(123),
			External: []core.CasmEntryPoint{
				{
					Offset:   42, // Test the uint64 offset
					Selector: felt.NewUnsafeFromString[felt.Felt]("0xabc"),
					Builtins: []string{"range_check"},
				},
			},
			Constructor: []core.CasmEntryPoint{},
			L1Handler:   []core.CasmEntryPoint{},
			Bytecode:    []felt.Felt{felt.UnsafeFromString[felt.Felt]("0x123")},
		}

		cairoClass := &core.SierraClass{
			Compiled: &casm,
		}

		mockState := mocks.NewMockStateReader(mockCtrl)
		mockState.EXPECT().Class(classHash).Return(&core.DeclaredClassDefinition{Class: cairoClass}, nil)
		rd.EXPECT().HeadState().Return(mockState, nopCloser, nil)

		resp, rpcErr := handler.CompiledCasm(classHash)
		require.Nil(t, rpcErr)

		// Verify that the offset is correctly passed as uint64
		require.Len(t, resp.EntryPointsByType.External, 1)
		assert.Equal(t, uint64(42), resp.EntryPointsByType.External[0].Offset)
		assert.Equal(
			t,
			felt.UnsafeFromString[felt.Felt]("0xabc"),
			resp.EntryPointsByType.External[0].Selector,
		)
		assert.Equal(t, []string{"range_check"}, resp.EntryPointsByType.External[0].Builtins)
		assert.Equal(t, fmt.Sprintf("0x%x", big.NewInt(123)), resp.Prime)
		assert.Equal(t, "1.0.0", resp.CompilerVersion)
	})
}

// The RPC-sync client decodes answers with encoding/json (go-ethereum's client), and the server
// encodes them with it.
func TestCompiledCasmResponseBytecodeSegmentLengths(t *testing.T) {
	decode := func(field string) (rpc.CompiledCasmResponse, error) {
		var casm rpc.CompiledCasmResponse
		err := json.Unmarshal([]byte(`{"bytecode":[],"hints":[]`+field+`}`), &casm)
		return casm, err
	}

	t.Run("decodes", func(t *testing.T) {
		tests := []struct {
			name  string
			field string
			want  rpc.BytecodeSegmentLengths
		}{
			{
				"bare zero, as Pathfinder serves empty classes",
				`,"bytecode_segment_lengths":0`,
				rpc.BytecodeSegmentLengths{0},
			},
			{"bare length", `,"bytecode_segment_lengths":15410`, rpc.BytecodeSegmentLengths{15410}},
			{"list", `,"bytecode_segment_lengths":[3,4]`, rpc.BytecodeSegmentLengths{3, 4}},
			{"absent", ``, nil},
			{"null", `,"bytecode_segment_lengths":null`, nil},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				casm, err := decode(test.field)
				require.NoError(t, err)
				assert.Equal(t, test.want, casm.BytecodeSegmentLengths)
			})
		}
	})

	t.Run("rejects", func(t *testing.T) {
		for _, value := range []string{`"0"`, `{}`, `[[1],2]`, `1.5`} {
			t.Run(value, func(t *testing.T) {
				_, err := decode(`,"bytecode_segment_lengths":` + value)
				require.Error(t, err)
			})
		}
	})

	t.Run("encodes as a list", func(t *testing.T) {
		data, err := json.Marshal(rpc.CompiledCasmResponse{
			BytecodeSegmentLengths: rpc.BytecodeSegmentLengths{0},
		})
		require.NoError(t, err)
		assert.Contains(t, string(data), `"bytecode_segment_lengths":[0]`)

		data, err = json.Marshal(rpc.CompiledCasmResponse{})
		require.NoError(t, err)
		assert.NotContains(t, string(data), "bytecode_segment_lengths")
	})
}
