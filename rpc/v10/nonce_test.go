package rpcv10_test

import (
	"testing"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/mocks"
	rpc "github.com/NethermindEth/juno/rpc/v10"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestNoncePreConfirmed(t *testing.T) {
	mockCtrl := gomock.NewController(t)

	mockReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	logger := log.NewNopZapLogger()
	handler := rpc.New(mockReader, mockSyncReader, nil, logger)

	targetAddress := felt.FromUint64[felt.Address](1234)
	mockState := mocks.NewMockStateReader(mockCtrl)

	expectedNonce := felt.NewFromUint64[felt.Felt](1)

	//nolint:dupl //  similar structure with class test, different endpoint.
	t.Run("blockID - pre_confirmed", func(t *testing.T) {
		stateDiff := core.EmptyStateDiff()
		stateDiff.Nonces[targetAddress] = expectedNonce

		preConfirmed := pending.PreConfirmed{
			Block: &core.Block{
				Header: &core.Header{
					Number: 2,
				},
			},
			StateUpdate: &core.StateUpdate{
				StateDiff: &stateDiff,
			},
		}
		mockSyncReader.EXPECT().RequestPreConfirmedChain().Return(mustNewChain(t, &preConfirmed), nil)
		mockReader.EXPECT().StateAtBlockNumber(preConfirmed.Block.Number-1).
			Return(mockState, nopCloser, nil)
		preConfirmedBlockID := rpc.BlockIDPreConfirmed()
		nonce, rpcErr := handler.Nonce(&preConfirmedBlockID, &targetAddress)
		require.Nil(t, rpcErr)
		require.Equal(t, expectedNonce, nonce)
	})

	//nolint:dupl // shares structure with the class-hash tip test but exercises nonce resolution
	t.Run("blockID - pre_confirmed multi-block chain returns tip nonce", func(t *testing.T) {
		oldNonce := felt.NewFromUint64[felt.Felt](42)

		baseStateDiff := core.EmptyStateDiff()
		baseStateDiff.Nonces[targetAddress] = oldNonce
		tipStateDiff := core.EmptyStateDiff()
		tipStateDiff.Nonces[targetAddress] = expectedNonce

		baseEntry := &pending.PreConfirmed{
			Block:       &core.Block{Header: &core.Header{Number: 2}},
			StateUpdate: &core.StateUpdate{StateDiff: &baseStateDiff},
		}
		tipEntry := &pending.PreConfirmed{
			Block:       &core.Block{Header: &core.Header{Number: 3}},
			StateUpdate: &core.StateUpdate{StateDiff: &tipStateDiff},
		}
		mockSyncReader.EXPECT().RequestPreConfirmedChain().
			Return(mustNewChain(t, baseEntry, tipEntry), nil)
		// Base resolves to one block below the chain's bottom (2-1 = 1).
		mockReader.EXPECT().StateAtBlockNumber(uint64(1)).Return(mockState, nopCloser, nil)

		preConfirmedBlockID := rpc.BlockIDPreConfirmed()
		nonce, rpcErr := handler.Nonce(&preConfirmedBlockID, &targetAddress)
		require.Nil(t, rpcErr)
		require.Equal(t, expectedNonce, nonce)
	})
}
