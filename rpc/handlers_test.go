package rpc

import (
	"context"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/pending"
	"github.com/NethermindEth/juno/feed"
	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/mocks"
	rpcv10 "github.com/NethermindEth/juno/rpc/v10"
	rpcv9 "github.com/NethermindEth/juno/rpc/v9"
	"github.com/NethermindEth/juno/sync"
	"github.com/NethermindEth/juno/sync/preconfirmed"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/coder/websocket"
	"github.com/go-playground/validator/v10"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func TestVersion(t *testing.T) {
	const version = "1.2.3-rc1"

	handler := New(nil, nil, nil, version, nil, nil)

	ver, err := handler.Version()
	require.Nil(t, err)
	assert.Equal(t, version, ver)
}

func TestRun(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	t.Cleanup(mockCtrl.Finish)

	l1Sub := feed.New[*core.L1Head]()
	newHeadsSub := feed.New[*core.WithBloom[*core.Block]]()
	reorgSub := feed.New[*sync.ReorgBlockRange]()
	preConfirmedSub := feed.New[*core.WithBloom[*pending.PreConfirmed]]()

	mockBcReader := mocks.NewMockReader(mockCtrl)
	mockSyncReader := mocks.NewMockSyncReader(mockCtrl)
	mockBcReader.EXPECT().SubscribeL1Head().Return(
		blockchain.L1HeadSubscription{Subscription: l1Sub.Subscribe()},
	).AnyTimes()
	mockSyncReader.EXPECT().SubscribeNewHeads().Return(
		sync.NewHeadSubscription{Subscription: newHeadsSub.Subscribe()},
	).AnyTimes()
	mockSyncReader.EXPECT().SubscribeReorg().Return(
		sync.ReorgSubscription{Subscription: reorgSub.Subscribe()},
	).AnyTimes()
	mockSyncReader.EXPECT().SubscribePreConfirmed().Return(
		preconfirmed.Subscription{Subscription: preConfirmedSub.Subscribe()},
	).AnyTimes()

	handler := &Handler{
		rpcv9Handler:  rpcv9.New(mockBcReader, mockSyncReader, nil, nil),
		rpcv10Handler: rpcv10.New(mockBcReader, mockSyncReader, nil, nil),
		version:       "",
	}

	ctx, cancel := context.WithTimeout(t.Context(), 1*time.Second)
	t.Cleanup(cancel)

	err := handler.Run(ctx)
	require.NoError(t, err)
}

// TestHandlerParamValidatorCompatibility verifies that every handler registered in a version's
// method list has parameter types compatible with that version's validator. This prevents panics
// caused by cross-version type mismatch(e.g., rpcv9.TransactionType validated by rpcv10.Validator)
func TestHandlerParamValidatorCompatibility(t *testing.T) {
	t.Parallel()

	logger := log.NewNopZapLogger()
	handler := &Handler{
		rpcv9Handler:  rpcv9.New(nil, nil, nil, logger),
		rpcv10Handler: rpcv10.New(nil, nil, nil, logger),
		version:       "test",
	}

	methodsV10, _ := handler.MethodsV0_10()
	methodsV09, _ := handler.MethodsV0_9()

	versionTests := []struct {
		name      string
		methods   []jsonrpc.Method
		validator *validator.Validate
	}{
		{"v0.10", methodsV10, rpcv10.Validator()},
		{"v0.9", methodsV09, rpcv9.Validator()},
	}

	contextType := reflect.TypeFor[context.Context]()

	for _, vt := range versionTests {
		t.Run(vt.name, func(t *testing.T) {
			t.Parallel()
			for _, method := range vt.methods {
				t.Run(method.Name, func(t *testing.T) {
					t.Parallel()
					require.NotNil(t, method.Handler, "registered method %q must have a handler", method.Name)

					handlerType := reflect.TypeOf(method.Handler)
					require.Equal(
						t,
						reflect.Func,
						handlerType.Kind(),
						"registered method %q handler must be a function", method.Name,
					)

					startIdx := 0
					if handlerType.NumIn() > 0 && handlerType.In(0).Implements(contextType) {
						startIdx = 1
					}

					for i := startIdx; i < handlerType.NumIn(); i++ {
						visited := make(map[reflect.Type]bool)
						assertValidatorCompatible(t, vt.validator, handlerType.In(i), method.Name, i, visited)
					}
				})
			}
		})
	}
}

// assertValidatorCompatible creates a zero-value of the given type and validates it through
// the validator, asserting no panic. Recurses into struct fields, slice elements, and map values
// to catch nested type mismatches (e.g., LimitSlice[BroadcastedTransaction] where the zero-value
// slice is nil and dive tags won't exercise the element type).
func assertValidatorCompatible(
	t *testing.T,
	v *validator.Validate,
	paramType reflect.Type,
	methodName string,
	paramIdx int,
	visited map[reflect.Type]bool,
) {
	t.Helper()

	actualType := paramType
	for actualType.Kind() == reflect.Pointer {
		actualType = actualType.Elem()
	}

	if visited[actualType] {
		return
	}
	visited[actualType] = true

	switch actualType.Kind() {
	case reflect.Struct:
		zeroVal := reflect.New(actualType).Interface()
		require.NotPanics(t, func() {
			_ = v.Struct(zeroVal)
		}, "validator panicked for method %s, param %d (type %s)", methodName, paramIdx, paramType)

		// Walk exported fields to catch nested types not exercised by zero-value validation
		// (e.g., LimitSlice with nil Data slice won't trigger dive into element type)
		for field := range actualType.Fields() {
			if !field.IsExported() {
				continue
			}
			assertValidatorCompatible(t, v, field.Type, methodName, paramIdx, visited)
		}

	case reflect.Slice, reflect.Array:
		assertValidatorCompatible(t, v, actualType.Elem(), methodName, paramIdx, visited)

	case reflect.Map:
		assertValidatorCompatible(t, v, actualType.Elem(), methodName, paramIdx, visited)
	}
}

// TestSubscribeNewTransactionReceiptsPositionalParams checks that positional params of
// starknet_subscribeNewTransactionReceipts follow the spec order: finality_status, then
// sender_address.
func TestSubscribeNewTransactionReceiptsPositionalParams(t *testing.T) {
	t.Parallel()

	const request = `{"jsonrpc":"2.0","id":1,` +
		`"method":"starknet_subscribeNewTransactionReceipts",` +
		`"params":[["ACCEPTED_ON_L2"],["0x1"]]}`
	const subscriptionID = "42"
	const want = `{"jsonrpc":"2.0","result":"42","id":1}`

	logger := log.NewNopZapLogger()
	idGen := func() string { return subscriptionID }
	handler := &Handler{
		rpcv9Handler:  rpcv9.New(nil, nil, nil, logger).WithIDGen(idGen),
		rpcv10Handler: rpcv10.New(nil, nil, nil, logger).WithIDGen(idGen),
		version:       "test",
	}

	methodsV10, _ := handler.MethodsV0_10()
	methodsV09, _ := handler.MethodsV0_9()

	for name, methods := range map[string][]jsonrpc.Method{
		"v0.10": methodsV10,
		"v0.9":  methodsV09,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), logger)
			require.NoError(t, server.RegisterMethods(methods...))

			httpSrv := httptest.NewServer(jsonrpc.NewWebsocket(server, nil, logger))
			t.Cleanup(httpSrv.Close)

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			t.Cleanup(cancel)

			conn, _, err := websocket.Dial(ctx, httpSrv.URL, nil) //nolint:bodyclose
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.CloseNow() })

			require.NoError(t, conn.Write(ctx, websocket.MessageText, []byte(request)))
			_, got, err := conn.Read(ctx)
			require.NoError(t, err)
			require.JSONEq(t, want, string(got))
		})
	}
}
