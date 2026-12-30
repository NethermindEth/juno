package rpcv9_test

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpc "github.com/NethermindEth/juno/rpc/v9"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestSimulateTransactions(t *testing.T) {
	t.Parallel()
	n := &networks.Mainnet
	headsHeader := &core.Header{
		SequencerAddress: n.BlockHashMetaInfo.FallBackSequencerAddress,
		L1GasPriceETH:    new(felt.Zero[felt.Felt]()),
		L1GasPriceSTRK:   new(felt.Zero[felt.Felt]()),
		L1DAMode:         0,
		L1DataGasPrice: &core.GasPrice{
			PriceInWei: new(felt.Zero[felt.Felt]()),
			PriceInFri: new(felt.Zero[felt.Felt]()),
		},
		L2GasPrice: &core.GasPrice{
			PriceInWei: new(felt.Zero[felt.Felt]()),
			PriceInFri: new(felt.Zero[felt.Felt]()),
		},
	}
	defaultMockBehavior := func(
		mockReader *mocks.MockReader,
		_ *mocks.MockVM,
		mockState *mocks.MockStateReader,
	) {
		mockReader.EXPECT().Network().Return(n)
		mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
		mockReader.EXPECT().HeadsHeader().Return(headsHeader, nil)
	}
	tests := []struct {
		name            string
		stepsUsed       uint64
		err             *jsonrpc.Error
		mockBehavior    func(*mocks.MockReader, *mocks.MockVM, *mocks.MockStateReader)
		simulationFlags []rpc.SimulationFlag
		simulatedTxs    []rpc.SimulatedTransaction
	}{
		{ //nolint:dupl
			name:      "ok with zero values, skip fee",
			stepsUsed: 123,
			mockBehavior: func(
				mockReader *mocks.MockReader,
				mockVM *mocks.MockVM,
				mockState *mocks.MockStateReader,
			) {
				defaultMockBehavior(mockReader, mockVM, mockState)
				mockVM.EXPECT().Simulate([]core.Transaction{}, nil, &vm.BlockInfo{
					Header: headsHeader,
				}, mockState, vm.SimulateOptions{SkipChargeFee: true}).
					Return(vm.ExecutionResults{
						OverallFees:      []*felt.Felt{},
						DataAvailability: []core.DataAvailability{},
						GasConsumed:      []core.GasConsumed{},
						Traces:           []vm.TransactionTrace{},
						NumSteps:         uint64(123),
					}, nil)
			},
			simulationFlags: []rpc.SimulationFlag{rpc.SkipFeeChargeFlag},
			simulatedTxs:    []rpc.SimulatedTransaction{},
		},
		{ //nolint:dupl
			name:      "ok with zero values, skip validate",
			stepsUsed: 123,
			mockBehavior: func(
				mockReader *mocks.MockReader,
				mockVM *mocks.MockVM,
				mockState *mocks.MockStateReader,
			) {
				defaultMockBehavior(mockReader, mockVM, mockState)
				mockVM.EXPECT().Simulate([]core.Transaction{}, nil, &vm.BlockInfo{
					Header: headsHeader,
				}, mockState, vm.SimulateOptions{SkipValidate: true}).
					Return(vm.ExecutionResults{
						OverallFees:      []*felt.Felt{},
						DataAvailability: []core.DataAvailability{},
						GasConsumed:      []core.GasConsumed{},
						Traces:           []vm.TransactionTrace{},
						NumSteps:         uint64(123),
					}, nil)
			},
			simulationFlags: []rpc.SimulationFlag{rpc.SkipValidateFlag},
			simulatedTxs:    []rpc.SimulatedTransaction{},
		},
		{
			name: "transaction execution error",
			mockBehavior: func(
				mockReader *mocks.MockReader,
				mockVM *mocks.MockVM,
				mockState *mocks.MockStateReader,
			) {
				defaultMockBehavior(mockReader, mockVM, mockState)
				mockVM.EXPECT().Simulate([]core.Transaction{}, nil, &vm.BlockInfo{
					Header: headsHeader,
				}, mockState, vm.SimulateOptions{SkipValidate: true}).
					Return(vm.ExecutionResults{}, vm.TransactionExecutionError{
						Index: 44,
						Cause: json.RawMessage("oops"),
					})
			},
			simulationFlags: []rpc.SimulationFlag{rpc.SkipValidateFlag},
			err: rpccore.ErrTransactionExecutionError.CloneWithData(rpc.TransactionExecutionErrorData{
				TransactionIndex: 44,
				ExecutionError:   json.RawMessage("oops"),
			}),
		},
		{
			name: "inconsistent lengths error",
			mockBehavior: func(
				mockReader *mocks.MockReader,
				mockVM *mocks.MockVM,
				mockState *mocks.MockStateReader,
			) {
				defaultMockBehavior(mockReader, mockVM, mockState)
				mockVM.EXPECT().Simulate([]core.Transaction{}, nil, &vm.BlockInfo{
					Header: headsHeader,
				}, mockState, vm.SimulateOptions{SkipValidate: true}).
					Return(vm.ExecutionResults{
						OverallFees:      []*felt.Felt{new(felt.Zero[felt.Felt]())},
						DataAvailability: []core.DataAvailability{{L1Gas: 0}, {L1Gas: 0}},
						GasConsumed:      []core.GasConsumed{{L1Gas: 0, L1DataGas: 0, L2Gas: 0}},
						Traces:           []vm.TransactionTrace{{}},
						NumSteps:         uint64(0),
					}, nil)
			},
			simulationFlags: []rpc.SimulationFlag{rpc.SkipValidateFlag},
			err: rpccore.ErrInternal.CloneWithData(errors.New(
				"inconsistent lengths: 1 overall fees, 1 traces, 1 gas consumed, 2 data availability, 0 txns",
			)),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockReader := mocks.NewMockReader(mockCtrl)
			mockVM := mocks.NewMockVM(mockCtrl)
			mockState := mocks.NewMockStateReader(mockCtrl)

			test.mockBehavior(mockReader, mockVM, mockState)
			handler := rpc.New(mockReader, nil, mockVM, log.NewNopZapLogger())

			blockID := blockIDLatest(t)
			simulatedTxs, httpHeader, err := handler.SimulateTransactions(
				t.Context(),
				&blockID,
				rpc.BroadcastedTransactionInputs{},
				test.simulationFlags,
			)
			if test.err != nil {
				require.Equal(t, test.err, err)
				require.Nil(t, simulatedTxs)
				return
			}
			require.Nil(t, err)
			require.Equal(
				t,
				httpHeader.Get(rpc.ExecutionStepsHeader),
				strconv.FormatUint(test.stepsUsed, 10),
			)
			require.Equal(t, test.simulatedTxs, simulatedTxs)
		})
	}

	t.Run("pre_confirmed", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)

		mockReader := mocks.NewMockReader(mockCtrl)
		mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
		mockVM := mocks.NewMockVM(mockCtrl)
		handler := rpc.New(mockReader, mockSyncReader, mockVM, log.NewNopZapLogger())

		stateDiff := core.EmptyStateDiff()
		preConfirmed := pending.PreConfirmed{
			Block:       &core.Block{Header: &core.Header{Number: 2, Timestamp: 102}},
			StateUpdate: &core.StateUpdate{StateDiff: &stateDiff},
		}
		mockReader.EXPECT().Network().Return(n)
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmed), nil)
		mockReader.EXPECT().StateAtBlockNumber(preConfirmed.Block.Number-1).
			Return(mocks.NewMockStateReader(mockCtrl), nopCloser, nil)
		mockVM.EXPECT().Simulate(
			[]core.Transaction{},
			nil,
			&vm.BlockInfo{Header: preConfirmed.Block.Header},
			gomock.Any(),
			vm.SimulateOptions{},
		).Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{},
			DataAvailability: []core.DataAvailability{},
			GasConsumed:      []core.GasConsumed{},
			Traces:           []vm.TransactionTrace{},
			NumSteps:         uint64(123),
		}, nil)

		blockID := blockIDPreConfirmed(t)
		simulatedTxs, httpHeader, err := handler.SimulateTransactions(
			t.Context(),
			&blockID,
			rpc.BroadcastedTransactionInputs{},
			nil,
		)
		require.Nil(t, err)
		require.Equal(t, "123", httpHeader.Get(rpc.ExecutionStepsHeader))
		require.Equal(t, []rpc.SimulatedTransaction{}, simulatedTxs)
	})
}

func TestSimulateTransactionsPreConfirmed(t *testing.T) {
	t.Parallel()
	node, next := devnet.NewPendingInvokeFixture(t, rpcVersion)
	fields := map[string]any{
		"block_id": "latest", "simulation_flags": []string{},
		"transactions": []json.RawMessage{json.RawMessage(next.String())},
	}
	response := node.Call(t, "starknet_simulateTransactions", devnet.JSONParams(t, fields))
	require.Empty(t, response.Result)
	devnet.RequireExecutionError(t, response.Error, 0, "nonce")

	fields["block_id"] = "pre_confirmed"
	var result []struct {
		Trace map[string]json.RawMessage `json:"transaction_trace"`
	}
	node.MustCall(t, "starknet_simulateTransactions", devnet.JSONParams(t, fields), &result)
	require.Len(t, result, 1)
	execute := result[0].Trace["execute_invocation"]
	require.NotEmpty(t, execute)
	require.NotContains(t, string(execute), "revert_reason")
}

func TestSimulateTransactionsShouldErrorWithoutSenderAddressOrResourceBounds(t *testing.T) {
	t.Parallel()
	n := &networks.Mainnet
	headsHeader := &core.Header{
		SequencerAddress: n.BlockHashMetaInfo.FallBackSequencerAddress,
		L1GasPriceETH:    new(felt.Zero[felt.Felt]()),
		L1GasPriceSTRK:   new(felt.Zero[felt.Felt]()),
		L1DAMode:         0,
		L1DataGasPrice: &core.GasPrice{
			PriceInWei: new(felt.Zero[felt.Felt]()),
			PriceInFri: new(felt.Zero[felt.Felt]()),
		},
		L2GasPrice: &core.GasPrice{
			PriceInWei: new(felt.Zero[felt.Felt]()),
			PriceInFri: new(felt.Zero[felt.Felt]()),
		},
	}

	version3 := felt.FromUint64[felt.TransactionVersion](3)

	tests := []struct {
		name         string
		transactions []rpc.BroadcastedTransaction
		err          *jsonrpc.Error
	}{
		{
			name: "declare transaction without sender address",
			transactions: []rpc.BroadcastedTransaction{
				{
					Transaction: rpc.Transaction{
						Version: &version3,
						Type:    rpc.TxnDeclare,
					},
				},
			},
			err: jsonrpc.Err(jsonrpc.InvalidParams, "sender_address is required for this transaction type"),
		},
		{
			name: "declare transaction without resource bounds",
			transactions: []rpc.BroadcastedTransaction{
				{
					Transaction: rpc.Transaction{
						Version:       &version3,
						Type:          rpc.TxnDeclare,
						SenderAddress: new(felt.Zero[felt.Address]()),
					},
				},
			},
			err: jsonrpc.Err(jsonrpc.InvalidParams, "resource_bounds is required for this transaction type"),
		},
		{
			name: "invoke transaction without sender address",
			transactions: []rpc.BroadcastedTransaction{
				{
					Transaction: rpc.Transaction{
						Version: &version3,
						Type:    rpc.TxnInvoke,
					},
				},
			},
			err: jsonrpc.Err(jsonrpc.InvalidParams, "sender_address is required for this transaction type"),
		},
		{
			name: "invoke transaction without resource bounds",
			transactions: []rpc.BroadcastedTransaction{
				{
					Transaction: rpc.Transaction{
						Version:       &version3,
						Type:          rpc.TxnInvoke,
						SenderAddress: new(felt.Zero[felt.Address]()),
					},
				},
			},
			err: jsonrpc.Err(jsonrpc.InvalidParams, "resource_bounds is required for this transaction type"),
		},
		{
			name: "deploy account transaction without resource bounds",
			transactions: []rpc.BroadcastedTransaction{
				{
					Transaction: rpc.Transaction{
						Version: &version3,
						Type:    rpc.TxnDeployAccount,
					},
				},
			},
			err: jsonrpc.Err(jsonrpc.InvalidParams, "resource_bounds is required for this transaction type"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockReader := mocks.NewMockReader(mockCtrl)
			mockVM := mocks.NewMockVM(mockCtrl)
			mockState := mocks.NewMockStateReader(mockCtrl)

			mockReader.EXPECT().Network().Return(n)
			mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
			mockReader.EXPECT().HeadsHeader().Return(headsHeader, nil)

			handler := rpc.New(mockReader, nil, mockVM, log.NewNopZapLogger())

			blockID := blockIDLatest(t)
			_, _, err := handler.SimulateTransactions(
				t.Context(),
				&blockID,
				rpc.BroadcastedTransactionInputs{Data: test.transactions},
				[]rpc.SimulationFlag{},
			)
			if test.err != nil {
				require.Equal(t, test.err, err)
				return
			}
			require.Nil(t, err)
		})
	}
}
