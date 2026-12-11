package rpcv10_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core/crypto"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/stretchr/testify/require"
)

const rpcVersion = devnet.Version0_10

var strk = networks.DefaultFeeTokenAddresses.StrkL2TokenAddress

func selector(name string) string {
	s := crypto.StarknetKeccak([]byte(name))
	return s.String()
}

func callParams(contract *felt.Address, function, blockID string, calldata ...string) string {
	quoted := make([]string, len(calldata))
	for i := range calldata {
		quoted[i] = strconv.Quote(calldata[i])
	}
	return fmt.Sprintf(
		`{"request":{"contract_address":%q,"entry_point_selector":%q,"calldata":[%s]},`+
			`"block_id":%s}`,
		contract.String(), selector(function), strings.Join(quoted, ","), blockID,
	)
}

func strkBalance(t *testing.T, node *devnet.Node, blockID string, owner *felt.Address) felt.Felt {
	t.Helper()
	params := callParams(&strk, "balanceOf", blockID, owner.String())
	var balance []felt.Felt
	node.MustCall(t, "starknet_call", params, &balance)
	require.Len(t, balance, 2) // u256: low, high
	require.True(t, balance[1].IsZero(), "every devnet balance is below 2^128")
	return balance[0]
}

// actualFee returns the fee of the transaction, which must have succeeded.
func actualFee(t *testing.T, node *devnet.Node, hash *felt.TransactionHash) felt.Felt {
	t.Helper()
	var receipt struct {
		ExecutionStatus string `json:"execution_status"`
		ActualFee       struct {
			Amount felt.Felt `json:"amount"`
			Unit   string    `json:"unit"`
		} `json:"actual_fee"`
	}
	params := fmt.Sprintf(`{"transaction_hash":%q}`, hash.String())
	node.MustCall(t, "starknet_getTransactionReceipt", params, &receipt)
	require.Equal(t, "SUCCEEDED", receipt.ExecutionStatus)
	require.Equal(t, "FRI", receipt.ActualFee.Unit)
	return receipt.ActualFee.Amount
}

func blockHash(t *testing.T, node *devnet.Node, number uint64) string {
	t.Helper()
	var block struct {
		BlockHash string `json:"block_hash"`
	}
	params := fmt.Sprintf(`{"block_id":{"block_number":%d}}`, number)
	node.MustCall(t, "starknet_getBlockWithTxHashes", params, &block)
	return block.BlockHash
}

type feeEstimate struct {
	L1GasConsumed     felt.Felt `json:"l1_gas_consumed"`
	L1GasPrice        felt.Felt `json:"l1_gas_price"`
	L2GasConsumed     felt.Felt `json:"l2_gas_consumed"`
	L2GasPrice        felt.Felt `json:"l2_gas_price"`
	L1DataGasConsumed felt.Felt `json:"l1_data_gas_consumed"`
	L1DataGasPrice    felt.Felt `json:"l1_data_gas_price"`
	OverallFee        felt.Felt `json:"overall_fee"`
	Unit              string    `json:"unit"`
}

// gasCost returns the sum of the consumed gas times its price, for each resource.
func (f *feeEstimate) gasCost() felt.Felt {
	var cost, resourceCost felt.Felt
	cost.Add(&cost, resourceCost.Mul(&f.L1GasConsumed, &f.L1GasPrice))
	cost.Add(&cost, resourceCost.Mul(&f.L2GasConsumed, &f.L2GasPrice))
	cost.Add(&cost, resourceCost.Mul(&f.L1DataGasConsumed, &f.L1DataGasPrice))
	return cost
}

// requireExecutionError checks that the error is a TRANSACTION_EXECUTION_ERROR of the
// transaction at the index, with the reason in its execution error.
func requireExecutionError(t *testing.T, rpcErr json.RawMessage, index int, reason string) {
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
	require.Equal(t, 41, got.Code)
	require.Equal(t, "Transaction execution error", got.Message)
	require.Equal(t, index, got.Data.TransactionIndex)
	require.Contains(t, string(got.Data.ExecutionError), reason)
}

// sortedSets decodes the JSON and sorts each array in each state_diff and initial_reads. The
// spec does not fix the order of these arrays.
func sortedSets(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var value any
	require.NoError(t, json.Unmarshal(raw, &value))
	sortSets(t, value, false)
	return value
}

func sortSets(t *testing.T, value any, inSet bool) {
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

// requireInvalidParams checks that the error is INVALID_PARAMS and that its data names the
// field.
func requireInvalidParams(t *testing.T, rpcErr json.RawMessage, field string) {
	t.Helper()
	var got struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Data    string `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rpcErr, &got), string(rpcErr))
	require.Equal(t, -32602, got.Code)
	require.Equal(t, "Invalid Params", got.Message)
	require.Contains(t, got.Data, field)
}
