package rpc_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/rpc"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
	rpcv9 "github.com/NethermindEth/juno/rpc/v9"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/coder/websocket"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/require"
)

// TestSubscribeNewTransactionReceiptsParamsOrder checks that
// starknet_subscribeNewTransactionReceipts takes its positional params in the spec order
// (finality_status, then sender_address). Named params carry no order, so only positional
// params can catch a mismatch with the spec.
func TestSubscribeNewTransactionReceiptsParamsOrder(t *testing.T) {
	t.Parallel()

	const request = `{"jsonrpc":"2.0","id":1,` +
		`"method":"starknet_subscribeNewTransactionReceipts",` +
		`"params":[["ACCEPTED_ON_L2"],["0x1"]]}`

	logger := log.NewNopZapLogger()
	chain := blockchain.New(memory.New(), &networks.Mainnet)
	handler := rpc.New(chain, new(sync.NoopSynchronizer), nil, "test", logger, &networks.Mainnet)

	methodsV10, _ := handler.MethodsV0_10()
	methodsV09, _ := handler.MethodsV0_9()

	for name, tc := range map[string]struct {
		methods   []jsonrpc.Method
		validator jsonrpc.Validator
	}{
		"v0.10": {methodsV10, rpcv10.Validator()},
		"v0.9":  {methodsV09, rpcv9.Validator()},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), logger).
				WithValidator(tc.validator)
			require.NoError(t, server.RegisterMethods(tc.methods...))

			httpSrv := httptest.NewServer(jsonrpc.NewWebsocket(server, nil, logger))
			t.Cleanup(httpSrv.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			t.Cleanup(cancel)

			conn, _, err := websocket.Dial(ctx, httpSrv.URL, nil) //nolint:bodyclose // lib closes Body
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.CloseNow() })

			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(request)))
			_, got, err := conn.Read(ctx)
			require.NoError(t, err)

			var resp struct {
				ID     int             `json:"id"`
				Result string          `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			require.NoError(t, json.Unmarshal(got, &resp), string(got))
			require.Nil(t, resp.Error, string(got))
			require.Equal(t, 1, resp.ID)
			require.NotEmpty(t, resp.Result, string(got))
		})
	}
}
