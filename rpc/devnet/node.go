// Package devnet starts in-process Juno nodes for RPC tests. A node has a real chain, the real
// VM and the JSON-RPC server of one RPC version, set up as the juno command does. The package
// also has helpers that read and check the RPC responses.
package devnet

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core/felt"
	"github.com/NethermindEth/juno/db"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/node"
	"github.com/NethermindEth/juno/rpc"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
	rpcv9 "github.com/NethermindEth/juno/rpc/v9"
	"github.com/NethermindEth/juno/starknet/compiler"
	"github.com/NethermindEth/juno/sync"
	// The chain stores classes and transactions as tagged CBOR.
	_ "github.com/NethermindEth/juno/utils/cbor/registry"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/NethermindEth/juno/vm"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/require"
)

// Version is an RPC version that a node serves.
type Version string

// Version0_9 and Version0_10 are the RPC versions v0.9 and v0.10.
const (
	Version0_9  Version = "v0.9"
	Version0_10 Version = "v0.10"
)

// The defaults of the juno command.
const (
	maxBatchElements      = 1000
	maxBatchResponseBytes = 64 * db.Megabyte
)

// Node is an in-process Juno node with the JSON-RPC server of one RPC version.
type Node struct {
	Chain  *blockchain.Blockchain
	server http.Handler
}

// Response is a JSON-RPC response with the HTTP header of its HTTP response. It holds a result
// or an error.
type Response struct {
	Result json.RawMessage
	Error  json.RawMessage
	Header http.Header
}

func chainInfo(network *networks.Network) *vm.ChainInfo {
	return &vm.ChainInfo{
		ChainID:           network.L2ChainID,
		FeeTokenAddresses: networks.DefaultFeeTokenAddresses,
	}
}

// newVM returns the VM of the RPC handler, with the VM limits of the juno command.
func newVM(network *networks.Network, logger log.Logger) vm.VM {
	maxVMs := 3 * runtime.GOMAXPROCS(0)
	nodeVM := vm.New(chainInfo(network), false, logger)
	return node.NewThrottledVM(nodeVM, uint(maxVMs), uint64(2*maxVMs))
}

func newHandler(
	chain *blockchain.Blockchain, syncReader sync.Reader, network *networks.Network, logger log.Logger,
) *rpc.Handler {
	return rpc.New(chain, syncReader, newVM(network, logger), "devnet", logger, network).
		WithCompiler(compiler.NewUnsafe()).
		WithCallMaxSteps(vm.DefaultMaxSteps).
		WithCallMaxGas(vm.DefaultMaxGas)
}

func newNode(
	t testing.TB, version Version, chain *blockchain.Blockchain, handler *rpc.Handler,
) *Node {
	t.Helper()
	var (
		methods   []jsonrpc.Method
		validator jsonrpc.Validator
	)
	switch version {
	case Version0_9:
		methods, _ = handler.MethodsV0_9()
		validator = rpcv9.Validator()
	case Version0_10:
		methods, _ = handler.MethodsV0_10()
		validator = rpcv10.Validator()
	default:
		require.FailNow(t, "unknown RPC version", version)
	}

	logger := log.NewNopZapLogger()
	batchPool := pool.New().WithMaxGoroutines(2 * runtime.GOMAXPROCS(0))
	server := jsonrpc.NewServer(batchPool, logger).
		WithValidator(validator).
		WithMaxBatchElements(maxBatchElements).
		WithMaxBatchResponseBytes(maxBatchResponseBytes)
	require.NoError(t, server.RegisterMethods(methods...))
	return &Node{Chain: chain, server: jsonrpc.NewHTTP(server, logger)}
}

// Call sends a JSON-RPC request for the method with the params, and returns the response: a
// result or an error.
func (n *Node) Call(t testing.TB, method, params string) Response {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"` + method + `","params":` + params + `}`
	request := httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "/", strings.NewReader(body),
	)
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	n.server.ServeHTTP(recorder, request)

	var response struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   json.RawMessage `json:"error"`
	}
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &response))
	require.Equal(t, "2.0", response.JSONRPC)
	require.JSONEq(t, "1", string(response.ID))
	return Response{Result: response.Result, Error: response.Error, Header: recorder.Header()}
}

// MustCall calls the method with the params and decodes the result into result. The call must
// succeed.
func (n *Node) MustCall(t testing.TB, method, params string, result any) {
	t.Helper()
	response := n.Call(t, method, params)
	require.Empty(t, response.Error, "%s %s", method, params)
	require.NoError(t, json.Unmarshal(response.Result, result))
}

// CallParams returns the starknet_call params that call the function of the contract at the
// block.
func CallParams(contract *felt.Address, function, blockID string, calldata ...string) string {
	quoted := make([]string, len(calldata))
	for i := range calldata {
		quoted[i] = strconv.Quote(calldata[i])
	}
	selector := Selector(function)
	return fmt.Sprintf(
		`{"request":{"contract_address":%q,"entry_point_selector":%q,"calldata":[%s]},`+
			`"block_id":%s}`,
		contract.String(), selector.String(), strings.Join(quoted, ","), blockID,
	)
}

// STRKBalance returns the STRK balance of the owner at the block.
func (n *Node) STRKBalance(t testing.TB, blockID string, owner *felt.Address) felt.Felt {
	t.Helper()
	params := CallParams(&STRKAddress, "balanceOf", blockID, owner.String())
	var balance []felt.Felt
	n.MustCall(t, "starknet_call", params, &balance)
	require.Len(t, balance, 2) // u256: low, high
	require.True(t, balance[1].IsZero(), "every devnet balance is below 2^128")
	return balance[0]
}

// ActualFee returns the fee of the transaction. The transaction must have succeeded.
func (n *Node) ActualFee(t testing.TB, hash *felt.TransactionHash) felt.Felt {
	t.Helper()
	var receipt struct {
		ExecutionStatus string `json:"execution_status"`
		ActualFee       struct {
			Amount felt.Felt `json:"amount"`
			Unit   string    `json:"unit"`
		} `json:"actual_fee"`
	}
	params := fmt.Sprintf(`{"transaction_hash":%q}`, hash.String())
	n.MustCall(t, "starknet_getTransactionReceipt", params, &receipt)
	require.Equal(t, "SUCCEEDED", receipt.ExecutionStatus)
	require.Equal(t, "FRI", receipt.ActualFee.Unit)
	return receipt.ActualFee.Amount
}

// BlockHash returns the hash of the block with the number.
func (n *Node) BlockHash(t testing.TB, number uint64) string {
	t.Helper()
	var block struct {
		BlockHash string `json:"block_hash"`
	}
	params := fmt.Sprintf(`{"block_id":{"block_number":%d}}`, number)
	n.MustCall(t, "starknet_getBlockWithTxHashes", params, &block)
	return block.BlockHash
}

// EstimateFeeParams returns the starknet_estimateFee params.
func EstimateFeeParams(blockID, flags string, transactions ...Transaction) string {
	return executionParams("request", blockID, flags, transactions)
}

// SimulateParams returns the starknet_simulateTransactions params.
func SimulateParams(blockID, flags string, transactions ...Transaction) string {
	return executionParams("transactions", blockID, flags, transactions)
}

func executionParams(transactionsField, blockID, flags string, transactions []Transaction) string {
	encoded := make([]json.RawMessage, len(transactions))
	for i := range transactions {
		encoded[i] = json.RawMessage(transactions[i].String())
	}
	params, err := json.Marshal(map[string]any{
		transactionsField:  encoded,
		"block_id":         json.RawMessage(blockID),
		"simulation_flags": json.RawMessage(flags),
	})
	if err != nil {
		panic(fmt.Errorf("encoding execution params: %w", err))
	}
	return string(params)
}

// EstimateFee returns the fee estimates of the transactions. The call must succeed.
func (n *Node) EstimateFee(
	t testing.TB, blockID, flags string, transactions ...Transaction,
) []FeeEstimate {
	t.Helper()
	params := EstimateFeeParams(blockID, flags, transactions...)
	var estimates []FeeEstimate
	n.MustCall(t, "starknet_estimateFee", params, &estimates)
	require.Len(t, estimates, len(transactions))
	return estimates
}

// TraceBlockTransactions returns the traces of the transactions in the block. The call must
// succeed.
func (n *Node) TraceBlockTransactions(t testing.TB, blockID string) []TracedBlockTransaction {
	t.Helper()
	var traces []TracedBlockTransaction
	n.MustCall(t, "starknet_traceBlockTransactions", `{"block_id":`+blockID+`}`, &traces)
	return traces
}

// Simulate returns the simulated transactions. The call must succeed.
func (n *Node) Simulate(
	t testing.TB, blockID, flags string, transactions ...Transaction,
) []SimulatedTransaction {
	t.Helper()
	params := SimulateParams(blockID, flags, transactions...)
	var simulated []SimulatedTransaction
	n.MustCall(t, "starknet_simulateTransactions", params, &simulated)
	require.Len(t, simulated, len(transactions))
	return simulated
}
