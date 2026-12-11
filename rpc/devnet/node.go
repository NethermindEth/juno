// Package devnet starts in-process Juno nodes for RPC tests. A node has a real chain, the real
// VM and the JSON-RPC server of one RPC version, set up as the juno command does.
package devnet

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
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
