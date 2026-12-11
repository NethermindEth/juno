package devnet

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/NethermindEth/juno/core/felt"
	"github.com/stretchr/testify/require"
)

// Error codes of the RPC spec.
const (
	transactionExecutionError = 41
	invalidParams             = -32602
)

// FeeEstimate is the FEE_ESTIMATE of the RPC spec.
type FeeEstimate struct {
	L1GasConsumed     felt.Felt `json:"l1_gas_consumed"`
	L1GasPrice        felt.Felt `json:"l1_gas_price"`
	L2GasConsumed     felt.Felt `json:"l2_gas_consumed"`
	L2GasPrice        felt.Felt `json:"l2_gas_price"`
	L1DataGasConsumed felt.Felt `json:"l1_data_gas_consumed"`
	L1DataGasPrice    felt.Felt `json:"l1_data_gas_price"`
	OverallFee        felt.Felt `json:"overall_fee"`
	Unit              string    `json:"unit"`
}

// SimulatedTransaction is a SIMULATED_TRANSACTION of the RPC spec. The trace keeps its fields as
// JSON.
type SimulatedTransaction struct {
	TransactionTrace map[string]json.RawMessage `json:"transaction_trace"`
	FeeEstimation    FeeEstimate                `json:"fee_estimation"`
}

// TracedBlockTransaction is one element of the starknet_traceBlockTransactions result. The trace
// stays JSON.
type TracedBlockTransaction struct {
	TransactionHash felt.TransactionHash `json:"transaction_hash"`
	TraceRoot       json.RawMessage      `json:"trace_root"`
}

// GasCost returns the sum of the consumed gas times its price, for each resource.
func (f *FeeEstimate) GasCost() felt.Felt {
	var cost, resourceCost felt.Felt
	cost.Add(&cost, resourceCost.Mul(&f.L1GasConsumed, &f.L1GasPrice))
	cost.Add(&cost, resourceCost.Mul(&f.L2GasConsumed, &f.L2GasPrice))
	cost.Add(&cost, resourceCost.Mul(&f.L1DataGasConsumed, &f.L1DataGasPrice))
	return cost
}

// RequireExecutionError checks that the error is a TRANSACTION_EXECUTION_ERROR of the
// transaction at the index, with the reason in its execution error.
func RequireExecutionError(t testing.TB, rpcErr json.RawMessage, index int, reason string) {
	t.Helper()
	var got struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			TransactionIndex int             `json:"transaction_index"`
			ExecutionError   json.RawMessage `json:"execution_error"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rpcErr, &got), string(rpcErr))
	require.Equal(t, transactionExecutionError, got.Code)
	require.Equal(t, "Transaction execution error", got.Message)
	require.Equal(t, index, got.Data.TransactionIndex)
	require.Contains(t, string(got.Data.ExecutionError), reason)
}

// RequireInvalidParams checks that the error is INVALID_PARAMS and that its data names the
// field.
func RequireInvalidParams(t testing.TB, rpcErr json.RawMessage, field string) {
	t.Helper()
	var got struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rpcErr, &got), string(rpcErr))
	require.Equal(t, invalidParams, got.Code)
	require.Equal(t, "Invalid Params", got.Message)
	require.Contains(t, got.Data, field)
}

// SortedSets decodes the JSON and sorts each array in each state_diff and initial_reads. The
// spec does not fix the order of these arrays.
func SortedSets(t testing.TB, raw json.RawMessage) any {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal(raw, &value))
	sortSets(t, value, false)
	return value
}

func sortSets(t testing.TB, value any, inSet bool) {
	t.Helper()
	switch value := value.(type) {
	case map[string]any:
		for key, field := range value {
			sortSets(t, field, inSet || key == "state_diff" || key == "initial_reads")
		}
	case []any:
		for _, element := range value {
			sortSets(t, element, inSet)
		}
		if inSet {
			slices.SortFunc(value, func(a, b any) int {
				aJSON, err := json.Marshal(a)
				require.NoError(t, err)
				bJSON, err := json.Marshal(b)
				require.NoError(t, err)
				return slices.Compare(aJSON, bJSON)
			})
		}
	}
}
