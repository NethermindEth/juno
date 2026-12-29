package core2p2p_test

import (
	"testing"

	"github.com/NethermindEth/juno/adapters/core2p2p"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/stretchr/testify/assert"
)

func TestAdaptExecutionResourcesGas(t *testing.T) {
	resources := core2p2p.AdaptExecutionResources(&core.ExecutionResources{
		DataAvailability: &core.DataAvailability{L1Gas: 1, L1DataGas: 2},
		TotalGasConsumed: &core.GasConsumed{L1Gas: 3, L1DataGas: 2, L2Gas: 4},
	})

	assert.Equal(t, core2p2p.AdaptFelt(felt.NewFromUint64[felt.Felt](1)), resources.L1Gas)
	assert.Equal(t, core2p2p.AdaptFelt(felt.NewFromUint64[felt.Felt](2)), resources.L1DataGas)
	assert.Equal(t, core2p2p.AdaptFelt(felt.NewFromUint64[felt.Felt](3)), resources.TotalL1Gas)
	assert.Equal(t, core2p2p.AdaptFelt(felt.NewFromUint64[felt.Felt](4)), resources.L2Gas)
}
