package rpcv10_test

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/rpc/rpccore"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestEstimateFee(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	n := &networks.Mainnet

	mockReader := mocks.NewMockReader(mockCtrl)
	mockReader.EXPECT().Network().Return(n).AnyTimes()
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	mockVM := mocks.NewMockVM(mockCtrl)
	logger := log.NewNopZapLogger()
	handler := rpcv10.New(mockReader, mockSyncReader, mockVM, logger)

	mockState := mocks.NewMockStateReader(mockCtrl)
	mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil).AnyTimes()
	mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil).AnyTimes()

	blockID := rpcv10.BlockIDLatest()

	blockInfo := vm.BlockInfo{Header: &core.Header{}}
	t.Run("ok with zero values", func(t *testing.T) {
		mockVM.EXPECT().EstimateFee(
			[]core.Transaction{},
			nil,
			&blockInfo,
			mockState,
			vm.EstimateFeeOptions{}).
			Return(vm.ExecutionResults{
				OverallFees:      []*felt.Felt{},
				DataAvailability: []core.DataAvailability{},
				GasConsumed:      []core.GasConsumed{},
				Traces:           []vm.TransactionTrace{},
				NumSteps:         uint64(123),
			}, nil)

		_, httpHeader, err := handler.EstimateFee(
			t.Context(),
			rpcv10.BroadcastedTransactionInputs{},
			[]rpcv10.EstimateFlag{},
			&blockID,
		)
		require.Nil(t, err)
		assert.Equal(t, httpHeader.Get(rpcv10.ExecutionStepsHeader), "123")
	})

	t.Run("ok with zero values, skip validate", func(t *testing.T) {
		mockVM.EXPECT().EstimateFee(
			[]core.Transaction{},
			nil,
			&blockInfo,
			mockState,
			vm.EstimateFeeOptions{
				SkipValidate: true,
			}).
			Return(
				vm.ExecutionResults{
					OverallFees:      []*felt.Felt{},
					DataAvailability: []core.DataAvailability{},
					GasConsumed:      []core.GasConsumed{},
					Traces:           []vm.TransactionTrace{},
					NumSteps:         uint64(123),
				},
				nil,
			)

		_, httpHeader, err := handler.EstimateFee(
			t.Context(),
			rpcv10.BroadcastedTransactionInputs{},
			[]rpcv10.EstimateFlag{
				rpcv10.EstimateSkipValidateFlag,
			},
			&blockID,
		)
		require.Nil(t, err)
		assert.Equal(t, httpHeader.Get(rpcv10.ExecutionStepsHeader), "123")
	})

	t.Run("pre_confirmed", func(t *testing.T) {
		stateDiff := core.EmptyStateDiff()
		preConfirmed := pending.PreConfirmed{
			Block:       &core.Block{Header: &core.Header{Number: 2, Timestamp: 102}},
			StateUpdate: &core.StateUpdate{StateDiff: &stateDiff},
		}
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmed), nil)
		mockReader.EXPECT().StateAtBlockNumber(preConfirmed.Block.Number-1).
			Return(mockState, nopCloser, nil)
		mockVM.EXPECT().EstimateFee(
			[]core.Transaction{},
			nil,
			&vm.BlockInfo{Header: preConfirmed.Block.Header},
			gomock.Any(),
			vm.EstimateFeeOptions{}).
			Return(vm.ExecutionResults{
				OverallFees:      []*felt.Felt{},
				DataAvailability: []core.DataAvailability{},
				GasConsumed:      []core.GasConsumed{},
				Traces:           []vm.TransactionTrace{},
				NumSteps:         uint64(123),
			}, nil)

		preConfirmedID := rpcv10.BlockIDPreConfirmed()
		_, httpHeader, err := handler.EstimateFee(
			t.Context(),
			rpcv10.BroadcastedTransactionInputs{},
			[]rpcv10.EstimateFlag{},
			&preConfirmedID,
		)
		require.Nil(t, err)
		assert.Equal(t, httpHeader.Get(rpcv10.ExecutionStepsHeader), "123")
	})

	t.Run("transaction execution error", func(t *testing.T) {
		mockVM.EXPECT().EstimateFee(
			[]core.Transaction{},
			nil,
			&blockInfo,
			mockState,
			vm.EstimateFeeOptions{
				SkipValidate: true,
			}).
			Return(vm.ExecutionResults{}, vm.TransactionExecutionError{
				Index: 44,
				Cause: json.RawMessage("oops"),
			})

		_, httpHeader, err := handler.EstimateFee(
			t.Context(),
			rpcv10.BroadcastedTransactionInputs{},
			[]rpcv10.EstimateFlag{rpcv10.EstimateSkipValidateFlag},
			&blockID,
		)
		require.Equal(t, rpccore.ErrTransactionExecutionError.CloneWithData(
			rpcv10.TransactionExecutionErrorData{
				TransactionIndex: 44,
				ExecutionError:   json.RawMessage("oops"),
			}), err)
		require.Equal(t, httpHeader.Get(rpcv10.ExecutionStepsHeader), "0")
	})

	t.Run("transaction with invalid contract class", func(t *testing.T) {
		invalidTx := rpcv10.BroadcastedTransaction{
			Transaction: rpcv10.Transaction{
				Type:          rpcv10.TxnDeclare,
				Version:       felt.NewUnsafeFromString[felt.TransactionVersion]("0x3"),
				Nonce:         felt.NewUnsafeFromString[felt.Felt]("0x0"),
				MaxFee:        felt.NewUnsafeFromString[felt.Felt]("0x1"),
				SenderAddress: felt.NewUnsafeFromString[felt.Address]("0x2"),
				Signature: &felt.Slice[felt.Felt]{
					felt.UnsafeFromString[felt.Felt]("0x123"),
				},
			},
			ContractClass: &rpcv10.ContractClass{},
		}
		_, _, err := handler.EstimateFee(
			t.Context(),
			rpcv10.BroadcastedTransactionInputs{
				Data: []rpcv10.BroadcastedTransaction{
					invalidTx,
				},
			},
			[]rpcv10.EstimateFlag{},
			&blockID,
		)
		expectedErr := &jsonrpc.Error{
			Code:    jsonrpc.InvalidParams,
			Message: "Invalid Params",
			Data:    "resource_bounds is required for this transaction type",
		}
		require.Equal(t, expectedErr, err)
	})
}

func TestEstimateMessageFee(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	defer mockCtrl.Finish()

	n := &networks.Mainnet
	mockReader := mocks.NewMockReader(mockCtrl)
	mockReader.EXPECT().Network().Return(n).AnyTimes()
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	mockVM := mocks.NewMockVM(mockCtrl)
	logger := log.NewNopZapLogger()
	handler := rpcv10.New(mockReader, mockSyncReader, mockVM, logger)

	blockID := rpcv10.BlockIDLatest()
	to := felt.FromUint64[felt.Address](0xABCD)
	msg := &rpcv10.MsgFromL1{
		To:       to,
		Selector: felt.FromUint64[felt.Felt](0x1),
		Payload:  []felt.Felt{felt.FromUint64[felt.Felt](0xCAFE)},
	}

	t.Run("contract not found returns ErrContractNotFound", func(t *testing.T) {
		mockState := mocks.NewMockStateReader(mockCtrl)
		mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
		mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil)
		mockState.EXPECT().ContractClassHash(&msg.To).Return(felt.ClassHash{}, errors.New("missing"))

		_, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
		require.Equal(t, rpccore.ErrContractNotFound, err)
	})

	t.Run("block not found returns ErrBlockNotFound", func(t *testing.T) {
		mockReader.EXPECT().StateAtBlockNumber(uint64(123)).Return(nil, nil, db.ErrKeyNotFound)
		blockID := rpcv10.BlockIDFromNumber(123)
		_, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
		require.Equal(t, rpccore.ErrBlockNotFound, err)
	})

	t.Run("happy path returns FeeEstimate", func(t *testing.T) {
		mockState := mocks.NewMockStateReader(mockCtrl)
		mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
		mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil)
		mockState.EXPECT().ContractClassHash(&msg.To).Return(felt.ClassHash{}, nil)

		mockVM.EXPECT().EstimateFee(
			gomock.Any(),
			nil,
			gomock.Any(),
			mockState,
			gomock.Any(),
		).Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{felt.NewFromUint64[felt.Felt](42)},
			DataAvailability: []core.DataAvailability{{}},
			GasConsumed:      []core.GasConsumed{{L1Gas: 1, L2Gas: 2, L1DataGas: 3}},
			Traces:           []vm.TransactionTrace{{Type: vm.TxnL1Handler}},
			NumSteps:         10,
		}, nil)

		feeEstimate, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
		require.Nil(t, err)
		assert.NotEmpty(t, feeEstimate)
	})

	t.Run("pre_confirmed", func(t *testing.T) {
		// The receiving contract is only deployed in the pre_confirmed block
		stateDiff := core.EmptyStateDiff()
		stateDiff.DeployedContracts[msg.To] = felt.NewFromUint64[felt.ClassHash](0x1234)
		preConfirmed := pending.PreConfirmed{
			Block:       &core.Block{Header: &core.Header{Number: 2, Timestamp: 102}},
			StateUpdate: &core.StateUpdate{StateDiff: &stateDiff},
		}
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, &preConfirmed), nil)
		mockReader.EXPECT().StateAtBlockNumber(preConfirmed.Block.Number-1).
			Return(mocks.NewMockStateReader(mockCtrl), nopCloser, nil)

		mockVM.EXPECT().EstimateFee(
			gomock.Any(),
			nil,
			&vm.BlockInfo{Header: preConfirmed.Block.Header},
			gomock.Any(),
			gomock.Any(),
		).Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{felt.NewFromUint64[felt.Felt](42)},
			DataAvailability: []core.DataAvailability{{}},
			GasConsumed:      []core.GasConsumed{{L1Gas: 1, L2Gas: 2, L1DataGas: 3}},
			Traces:           []vm.TransactionTrace{{Type: vm.TxnL1Handler}},
			NumSteps:         10,
		}, nil)

		preConfirmedID := rpcv10.BlockIDPreConfirmed()
		feeEstimate, _, err := handler.EstimateMessageFee(t.Context(), msg, &preConfirmedID)
		require.Nil(t, err)
		assert.NotEmpty(t, feeEstimate)
	})

	t.Run("overall fee below the minimum is raised to the minimum", func(t *testing.T) {
		mockState := mocks.NewMockStateReader(mockCtrl)
		mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
		mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil)
		mockState.EXPECT().ContractClassHash(&msg.To).Return(felt.ClassHash{}, nil)

		mockVM.EXPECT().EstimateFee(
			gomock.Any(),
			nil,
			gomock.Any(),
			mockState,
			gomock.Any(),
		).Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{felt.NewFromUint64[felt.Felt](42)},
			DataAvailability: []core.DataAvailability{{}},
			GasConsumed:      []core.GasConsumed{{L1Gas: 1, L2Gas: 2, L1DataGas: 3}},
			Traces:           []vm.TransactionTrace{{Type: vm.TxnL1Handler}},
		}, nil)

		got, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
		require.Nil(t, err)
		assert.Equal(t, rpccore.MinL1ToL2MessageFee, *got.OverallFee)
		assert.Equal(t, uint64(1), got.L1GasConsumed.Uint64())
	})

	t.Run("overall fee above the minimum is unchanged", func(t *testing.T) {
		mockState := mocks.NewMockStateReader(mockCtrl)
		mockReader.EXPECT().HeadState().Return(mockState, nopCloser, nil)
		mockReader.EXPECT().HeadsHeader().Return(&core.Header{}, nil)
		mockState.EXPECT().ContractClassHash(&msg.To).Return(felt.ClassHash{}, nil)

		want := felt.FromUint64[felt.Felt](60_000_000_000_000)
		mockVM.EXPECT().EstimateFee(
			gomock.Any(),
			nil,
			gomock.Any(),
			mockState,
			gomock.Any(),
		).Return(vm.ExecutionResults{
			OverallFees:      []*felt.Felt{&want},
			DataAvailability: []core.DataAvailability{{}},
			GasConsumed:      []core.GasConsumed{{}},
			Traces:           []vm.TransactionTrace{{Type: vm.TxnL1Handler}},
		}, nil)

		got, _, err := handler.EstimateMessageFee(t.Context(), msg, &blockID)
		require.Nil(t, err)
		assert.Equal(t, want, *got.OverallFee)
	})
}
