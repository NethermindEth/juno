package rpcv10_test

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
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
		simulationFlags []rpcv10.SimulationFlag
		simulatedTxs    []rpcv10.SimulatedTransaction
	}{
		{ //nolint:dupl // test data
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
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.SkipFeeChargeFlag},
			simulatedTxs:    []rpcv10.SimulatedTransaction{},
		},
		{ //nolint:dupl // test data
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
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.SkipValidateFlag},
			simulatedTxs:    []rpcv10.SimulatedTransaction{},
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
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.SkipValidateFlag},
			err: rpccore.ErrTransactionExecutionError.CloneWithData(rpcv10.TransactionExecutionErrorData{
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
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.SkipValidateFlag},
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
			handler := rpcv10.New(mockReader, nil, mockVM, log.NewNopZapLogger())

			blockID := rpcv10.BlockIDLatest()
			simulatedTxs, httpHeader, err := handler.SimulateTransactions(
				t.Context(),
				&blockID,
				rpcv10.BroadcastedTransactionInputs{},
				test.simulationFlags,
			)
			if test.err != nil {
				require.Equal(t, test.err, err)
				require.Nil(t, simulatedTxs.SimulatedTransactions)
				return
			}
			require.Nil(t, err)
			require.Equal(
				t,
				httpHeader.Get(rpcv10.ExecutionStepsHeader),
				strconv.FormatUint(test.stepsUsed, 10),
			)
			require.Equal(t, test.simulatedTxs, simulatedTxs.SimulatedTransactions)
		})
	}

	t.Run("pre_confirmed", func(t *testing.T) {
		t.Parallel()
		mockCtrl := gomock.NewController(t)

		mockReader := mocks.NewMockReader(mockCtrl)
		mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
		mockVM := mocks.NewMockVM(mockCtrl)
		handler := rpcv10.New(mockReader, mockSyncReader, mockVM, log.NewNopZapLogger())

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

		blockID := rpcv10.BlockIDPreConfirmed()
		simulatedTxs, httpHeader, err := handler.SimulateTransactions(
			t.Context(),
			&blockID,
			rpcv10.BroadcastedTransactionInputs{},
			nil,
		)
		require.Nil(t, err)
		require.Equal(t, "123", httpHeader.Get(rpcv10.ExecutionStepsHeader))
		require.Equal(t, []rpcv10.SimulatedTransaction{}, simulatedTxs.SimulatedTransactions)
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

	version3 := felt.FromUint64[felt.TransactionVersion](3)

	tests := []struct {
		name         string
		transactions []rpcv10.BroadcastedTransaction
		err          *jsonrpc.Error
	}{
		{
			name: "declare transaction without sender address",
			transactions: []rpcv10.BroadcastedTransaction{
				{
					Transaction: rpcv10.Transaction{
						Version: &version3,
						Type:    rpcv10.TxnDeclare,
					},
				},
			},
			err: jsonrpc.Err(
				jsonrpc.InvalidParams,
				"sender_address is required for this transaction type",
			),
		},
		{
			name: "declare transaction without resource bounds",
			transactions: []rpcv10.BroadcastedTransaction{
				{
					Transaction: rpcv10.Transaction{
						Version:       &version3,
						Type:          rpcv10.TxnDeclare,
						SenderAddress: new(felt.Zero[felt.Address]()),
					},
				},
			},
			err: jsonrpc.Err(
				jsonrpc.InvalidParams,
				"resource_bounds is required for this transaction type",
			),
		},
		{
			name: "invoke transaction without sender address",
			transactions: []rpcv10.BroadcastedTransaction{
				{
					Transaction: rpcv10.Transaction{
						Version: &version3,
						Type:    rpcv10.TxnInvoke,
					},
				},
			},
			err: jsonrpc.Err(
				jsonrpc.InvalidParams,
				"sender_address is required for this transaction type",
			),
		},
		{
			name: "invoke transaction without resource bounds",
			transactions: []rpcv10.BroadcastedTransaction{
				{
					Transaction: rpcv10.Transaction{
						Version:       &version3,
						Type:          rpcv10.TxnInvoke,
						SenderAddress: new(felt.Zero[felt.Address]()),
					},
				},
			},
			err: jsonrpc.Err(
				jsonrpc.InvalidParams,
				"resource_bounds is required for this transaction type",
			),
		},
		{
			name: "deploy account transaction without resource bounds",
			transactions: []rpcv10.BroadcastedTransaction{
				{
					Transaction: rpcv10.Transaction{
						Version: &version3,
						Type:    rpcv10.TxnDeployAccount,
					},
				},
			},
			err: jsonrpc.Err(
				jsonrpc.InvalidParams,
				"resource_bounds is required for this transaction type",
			),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			mockCtrl := gomock.NewController(t)
			defer mockCtrl.Finish()

			mockReader := mocks.NewMockReader(mockCtrl)
			mockVM := mocks.NewMockVM(mockCtrl)

			mockReader.EXPECT().Network().Return(n)

			handler := rpcv10.New(mockReader, nil, mockVM, log.NewNopZapLogger())

			blockID := rpcv10.BlockIDLatest()
			_, _, err := handler.SimulateTransactions(
				t.Context(),
				&blockID,
				rpcv10.BroadcastedTransactionInputs{Data: test.transactions},
				[]rpcv10.SimulationFlag{},
			)
			if test.err != nil {
				require.Equal(t, test.err, err)
				return
			}
			require.Nil(t, err)
		})
	}
}

type initialReadsTestCase struct {
	name                 string
	traceFlags           []rpcv10.TraceFlag
	simulationFlags      []rpcv10.SimulationFlag
	initialReads         *vm.InitialReads
	expectedInitialReads *rpcv10.InitialReads
}

// initialReadsTestCases returns the shared test cases for testing RETURN_INITIAL_READS flag.
// These test cases are used by both TestSimulateTransactionsWithReturnInitialReads
// and TestTraceBlockTransactionsWithReturnInitialReads since they test the same
// initial reads behaviour.
func initialReadsTestCases() []initialReadsTestCase {
	addr := felt.FromUint64[felt.Address](123)
	key := felt.FromUint64[felt.Felt](456)
	value := felt.FromUint64[felt.Felt](789)

	return []initialReadsTestCase{
		{
			name:            "with flag and non-empty initial reads",
			traceFlags:      []rpcv10.TraceFlag{rpcv10.TraceReturnInitialReadsFlag},
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.ReturnInitialReadsFlag},
			initialReads: &vm.InitialReads{
				Storage: []vm.InitialReadsStorageEntry{
					{ContractAddress: addr, Key: key, Value: value},
				},
				Nonces:            []vm.InitialReadsNonceEntry{},
				ClassHashes:       []vm.InitialReadsClassHashEntry{},
				DeclaredContracts: []vm.InitialReadsDeclaredContractEntry{},
			},
			expectedInitialReads: &rpcv10.InitialReads{
				Storage:           []rpcv10.StorageEntry{{ContractAddress: addr, Key: key, Value: value}},
				Nonces:            []rpcv10.NonceEntry{},
				ClassHashes:       []rpcv10.ClassHashEntry{},
				DeclaredContracts: []rpcv10.DeclaredContractEntry{},
			},
		},
		{
			name:            "with flag but empty initial reads",
			traceFlags:      []rpcv10.TraceFlag{rpcv10.TraceReturnInitialReadsFlag},
			simulationFlags: []rpcv10.SimulationFlag{rpcv10.ReturnInitialReadsFlag},
			initialReads: &vm.InitialReads{
				Storage:           []vm.InitialReadsStorageEntry{},
				Nonces:            []vm.InitialReadsNonceEntry{},
				ClassHashes:       []vm.InitialReadsClassHashEntry{},
				DeclaredContracts: []vm.InitialReadsDeclaredContractEntry{},
			},
			expectedInitialReads: &rpcv10.InitialReads{
				Storage:           []rpcv10.StorageEntry{},
				Nonces:            []rpcv10.NonceEntry{},
				ClassHashes:       []rpcv10.ClassHashEntry{},
				DeclaredContracts: []rpcv10.DeclaredContractEntry{},
			},
		},
		{
			name:            "without flag",
			traceFlags:      []rpcv10.TraceFlag{},
			simulationFlags: []rpcv10.SimulationFlag{},
			initialReads: &vm.InitialReads{
				Storage: []vm.InitialReadsStorageEntry{
					{ContractAddress: addr, Key: key, Value: value},
				},
				Nonces:            []vm.InitialReadsNonceEntry{},
				ClassHashes:       []vm.InitialReadsClassHashEntry{},
				DeclaredContracts: []vm.InitialReadsDeclaredContractEntry{},
			},
			expectedInitialReads: nil,
		},
		{
			name:                 "with flag but VM returns no initial reads",
			traceFlags:           []rpcv10.TraceFlag{rpcv10.TraceReturnInitialReadsFlag},
			simulationFlags:      []rpcv10.SimulationFlag{rpcv10.ReturnInitialReadsFlag},
			initialReads:         nil,
			expectedInitialReads: nil,
		},
	}
}

func TestSimulateTransactionsWithReturnInitialReads(t *testing.T) {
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

	testCases := initialReadsTestCases()

	for _, test := range testCases {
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

			returnInitialReads := slices.Contains(test.traceFlags, rpcv10.TraceReturnInitialReadsFlag)

			version3 := felt.FromUint64[felt.TransactionVersion](3)
			senderAddr := felt.FromUint64[felt.Address](1)
			nonce := felt.FromUint64[felt.Felt](1)
			daMode := rpcv10.DAModeL1
			broadcastedTxns := []rpcv10.BroadcastedTransaction{{
				Transaction: rpcv10.Transaction{
					Version:               &version3,
					Type:                  rpcv10.TxnInvoke,
					SenderAddress:         &senderAddr,
					Nonce:                 &nonce,
					Tip:                   new(felt.Zero[felt.Felt]()),
					CallData:              &felt.Slice[felt.Felt]{},
					Signature:             &felt.Slice[felt.Felt]{felt.Zero[felt.Felt]()},
					PaymasterData:         &felt.Slice[felt.Felt]{},
					AccountDeploymentData: &felt.Slice[felt.Felt]{},
					NonceDAMode:           &daMode,
					FeeDAMode:             &daMode,
					ResourceBounds: &rpcv10.ResourceBoundsMap{
						L1Gas: rpcv10.ResourceBounds{
							MaxAmount:       felt.NewFromUint64[felt.Felt](1000),
							MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
						},
						L1DataGas: rpcv10.ResourceBounds{
							MaxAmount:       felt.NewFromUint64[felt.Felt](1000),
							MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
						},
						L2Gas: rpcv10.ResourceBounds{
							MaxAmount:       new(felt.Zero[felt.Felt]()),
							MaxPricePerUnit: new(felt.Zero[felt.Felt]()),
						},
					},
				},
			}}

			mockVM.EXPECT().Simulate(gomock.Any(), gomock.Any(), gomock.Any(), mockState,
				vm.SimulateOptions{ReturnInitialReads: returnInitialReads},
			).Return(vm.ExecutionResults{
				OverallFees:      []*felt.Felt{new(felt.Zero[felt.Felt]())},
				DataAvailability: []core.DataAvailability{{L1Gas: 0}},
				GasConsumed:      []core.GasConsumed{{L1Gas: 0, L1DataGas: 0, L2Gas: 0}},
				Traces:           []vm.TransactionTrace{{}},
				NumSteps:         100,
				InitialReads:     test.initialReads,
			}, nil)

			handler := rpcv10.New(mockReader, nil, mockVM, log.NewNopZapLogger())

			blockID := rpcv10.BlockIDLatest()
			simulatedTxs, _, err := handler.SimulateTransactions(
				t.Context(),
				&blockID,
				rpcv10.BroadcastedTransactionInputs{Data: broadcastedTxns},
				test.simulationFlags,
			)
			require.Nil(t, err)

			require.Equal(t, test.expectedInitialReads, simulatedTxs.InitialReads)
		})
	}
}

func TestSimulateTransactionsResponseMarshalJSON(t *testing.T) {
	simulated := []rpcv10.SimulatedTransaction{{
		FeeEstimation: rpcv10.FeeEstimate{OverallFee: felt.NewFromUint64[felt.Felt](7)},
	}}

	t.Run("without initial reads marshals as an array", func(t *testing.T) {
		data, err := json.Marshal(rpcv10.SimulateTransactionsResponse{SimulatedTransactions: simulated})
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(string(data), "["), string(data))
		require.NotContains(t, string(data), "initial_reads")
	})

	t.Run("with initial reads marshals as an object", func(t *testing.T) {
		data, err := json.Marshal(rpcv10.SimulateTransactionsResponse{
			SimulatedTransactions: simulated,
			InitialReads:          &rpcv10.InitialReads{},
		})
		require.NoError(t, err)
		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &decoded))
		require.Len(t, decoded, 2)
		require.Contains(t, decoded, "simulated_transactions")
		require.Contains(t, decoded, "initial_reads")
	})
}

func TestTraceBlockTransactionsResponseMarshalJSON(t *testing.T) {
	traces := []rpcv10.TracedBlockTransaction{
		{TransactionHash: felt.NewFromUint64[felt.TransactionHash](9)},
	}

	t.Run("without initial reads marshals as an array", func(t *testing.T) {
		data, err := json.Marshal(rpcv10.TraceBlockTransactionsResponse{Traces: traces})
		require.NoError(t, err)
		require.JSONEq(t, `[{"transaction_hash":"0x9"}]`, string(data))
	})

	t.Run("with initial reads marshals as an object", func(t *testing.T) {
		data, err := json.Marshal(rpcv10.TraceBlockTransactionsResponse{
			Traces:       traces,
			InitialReads: &rpcv10.InitialReads{},
		})
		require.NoError(t, err)
		var decoded map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(data, &decoded))
		require.Len(t, decoded, 2)
		require.JSONEq(t, `[{"transaction_hash":"0x9"}]`, string(decoded["traces"]))
		require.Contains(t, decoded, "initial_reads")
	})
}
