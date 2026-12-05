package jsonrpc_test

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"

	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/go-playground/validator/v10"
	"github.com/sourcegraph/conc"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
)

func TestServer_RegisterMethod(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	tests := map[string]struct {
		handler    any
		paramNames []jsonrpc.Parameter
		want       string
	}{
		"not a func handler": {
			handler: 44,
			want:    "handler must be a function",
		},
		"excess param names": {
			handler:    func() {},
			paramNames: []jsonrpc.Parameter{{Name: "param1"}},
			want:       "number of non-context function params and param names must match",
		},
		"missing param names": {
			handler:    func(param1, param2 int) {},
			paramNames: []jsonrpc.Parameter{{Name: "param1"}},
			want:       "number of non-context function params and param names must match",
		},
		"no return": {
			handler:    func(param1, param2 int) {},
			paramNames: []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			want:       "handler must return 2 or 3 values",
		},
		"int return": {
			handler:    func(param1, param2 int) (int, int) { return 0, 0 },
			paramNames: []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			want:       "second return value must be a *jsonrpc.Error for 2 tuple handler",
		},
		"no error return 3": {
			handler:    func(param1, param2 int) (int, int, int) { return 0, 0, 0 },
			paramNames: []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			want:       "third return value must be a *jsonrpc.Error for 3 tuple handler",
		},
		"no header return 3": {
			handler:    func(param1, param2 int) (int, int, *jsonrpc.Error) { return 0, 0, &jsonrpc.Error{} },
			paramNames: []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			want:       "second return value must be a http.Header for 3 tuple handler",
		},
		"no error return": {
			handler:    func(param1, param2 int) (any, int) { return 0, 0 },
			paramNames: []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			want:       "second return value must be a *jsonrpc.Error for 2 tuple handler",
		},
	}

	for desc, test := range tests {
		t.Run(desc, func(t *testing.T) {
			err := server.RegisterMethods(jsonrpc.Method{
				Name:    "method",
				Params:  test.paramNames,
				Handler: test.handler,
			})
			assert.EqualError(t, err, test.want, desc)
		})
	}

	t.Run("should not fail", func(t *testing.T) {
		err := server.RegisterMethods(jsonrpc.Method{
			Name:    "method",
			Params:  []jsonrpc.Parameter{{Name: "param1"}, {Name: "param2"}},
			Handler: func(param1, param2 int) (int, *jsonrpc.Error) { return 0, nil },
		})
		assert.NoError(t, err)
	})
}

// rejectingParam fails in its unmarshal method, as rpc param types do on bad input
type rejectingParam struct{}

func (*rejectingParam) UnmarshalJSON([]byte) error {
	return errors.New("unknown block tag 'foo'")
}

// caseClashParam has two names that differ only in case. v1 accepts a key that
// matches both, while v2 rejects it as ambiguous.
type caseClashParam struct {
	Lower int `json:"foo"`
	Upper int `json:"FOO"`
}

func TestHandle(t *testing.T) {
	type validationStruct struct {
		A int `validate:"min=1"`
	}
	methods := []jsonrpc.Method{
		{
			Name:   "method",
			Params: []jsonrpc.Parameter{{Name: "num"}, {Name: "shouldError", Optional: true}, {Name: "msg", Optional: true}},
			Handler: func(num *int, shouldError bool, data any) (any, *jsonrpc.Error) {
				if shouldError {
					return nil, &jsonrpc.Error{Code: 44, Message: "Expected Error", Data: data}
				}
				return struct {
					Doubled int `json:"doubled"`
				}{*num * 2}, nil
			},
		},
		{
			Name: "nilResult",
			Handler: func() (any, *jsonrpc.Error) {
				return nil, nil
			},
		},
		{
			Name:   "subtract",
			Params: []jsonrpc.Parameter{{Name: "minuend"}, {Name: "subtrahend"}},
			Handler: func(a, b int) (int, *jsonrpc.Error) {
				return a - b, nil
			},
		},
		{
			Name:   "update",
			Params: []jsonrpc.Parameter{{Name: "a"}, {Name: "b"}, {Name: "c"}, {Name: "d"}, {Name: "e"}},
			Handler: func(a, b, c, d, e int) (int, *jsonrpc.Error) {
				return 0, nil
			},
		},
		{
			Name:   "foobar",
			Params: []jsonrpc.Parameter{},
			Handler: func() (int, *jsonrpc.Error) {
				return 0, nil
			},
		},
		{
			Name:   "validation",
			Params: []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(v validationStruct) (int, *jsonrpc.Error) {
				return v.A, nil
			},
		},
		{
			Name:   "validationSlice",
			Params: []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(v []validationStruct) (int, *jsonrpc.Error) {
				return v[0].A, nil
			},
		},
		{
			Name:   "validationPointer",
			Params: []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(v *validationStruct) (int, *jsonrpc.Error) {
				return v.A, nil
			},
		},
		{
			Name:   "validationMapPointer",
			Params: []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(v map[string]*validationStruct) (int, *jsonrpc.Error) {
				return v["expectedkey"].A, nil
			},
		},
		{
			Name: "acceptsContext",
			Handler: func(ctx context.Context) (int, *jsonrpc.Error) {
				require.NotNil(t, ctx)
				return 0, nil
			},
		},
		{
			Name:   "acceptsContextAndTwoParams",
			Params: []jsonrpc.Parameter{{Name: "a"}, {Name: "b"}},
			Handler: func(ctx context.Context, a, b int) (int, *jsonrpc.Error) {
				require.NotNil(t, ctx)
				return b - a, nil
			},
		},
		{
			Name:   "errorsInternally",
			Params: []jsonrpc.Parameter{},
			Handler: func() (int, *jsonrpc.Error) {
				return 0, jsonrpc.Err(jsonrpc.InternalError, nil)
			},
		},
		{
			Name:   "singleOptionalParam",
			Params: []jsonrpc.Parameter{{Name: "param", Optional: true}},
			Handler: func(param *int) (int, *jsonrpc.Error) {
				return 0, nil
			},
		},
		{
			Name: "multipleOptionalParams",
			Params: []jsonrpc.Parameter{
				{Name: "param1"},
				{Name: "param2"},
				{Name: "param3", Optional: true},
				{Name: "param4", Optional: true},
			},
			Handler: func(param1 *int, param2 []int, param3 *int, param4 []int) (int, *jsonrpc.Error) {
				return 0, nil
			},
		},
		{
			Name:   "raw",
			Params: []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(param jsontext.Value) (string, *jsonrpc.Error) {
				return string(param), nil
			},
		},
		{
			Name:    "rejecting",
			Params:  []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(param rejectingParam) (int, *jsonrpc.Error) { return 0, nil },
		},
		{
			Name:    "caseClash",
			Params:  []jsonrpc.Parameter{{Name: "param"}},
			Handler: func(param caseClashParam) (int, *jsonrpc.Error) { return param.Lower + param.Upper, nil },
		},
	}

	listener := CountingEventListener{}
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger()).
		WithValidator(validator.New()).
		WithListener(&listener)
	require.NoError(t, server.RegisterMethods(methods...))

	tests := map[string]struct {
		req                  string
		res                  string
		checkNewRequestEvent bool
		checkFailedEvent     bool
	}{
		"wrong version": {
			req: `{"jsonrpc" : "1.0", "id" : 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"unsupported RPC request version"},"id":1}`,
		},

		"wrong version with null id": {
			req: `{"jsonrpc" : "1.0", "id" : null}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"unsupported RPC request version"},"id":null}`,
		},

		"non existent method": {
			req: `{"jsonrpc" : "2.0", "method" : "doesnotexits" , "id" : 2}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method Not Found"},"id":2}`,
		},

		"no params": {
			req: `{"jsonrpc" : "2.0", "method" : "method", "id" : 5}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"missing required params: num"},"id":5}`,
		},

		"too many params": {
			req: `{"jsonrpc" : "2.0", "method" : "method", "params" : [3, false, "error message", "too many"] , "id" : 3}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"expected between 1 and 3 params, got 4"},"id":3}`,
		},

		"list params": {
			req: `{"jsonrpc" : "2.0", "method" : "method", "params" : [3, false, "error message"] , "id" : 3}`,
			res: `{"jsonrpc":"2.0","result":{"doubled":6},"id":3}`,
		},

		"list params, should soft error": {
			req: `{"jsonrpc" : "2.0", "method" : "method", "params" : [3, true, "error message"] , "id" : 4}`,
			res: `{"jsonrpc":"2.0","error":{"code":44,"message":"Expected Error","data":"error message"},"id":4}`,
		},

		"named params": {
			req: `{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5, "shouldError" : false, "msg": "error message" } , "id" : 5}`,
			res: `{"jsonrpc":"2.0","result":{"doubled":10},"id":5}`,
		},

		"named params with defaults": {
			req: `{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 } , "id" : 5}`,
			res: `{"jsonrpc":"2.0","result":{"doubled":10},"id":5}`,
		},

		"named params, should soft error": {
			req: `{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5, "shouldError" : true } , "id" : 22}`,
			res: `{"jsonrpc":"2.0","error":{"code":44,"message":"Expected Error"},"id":22}`,
		},

		"missing nonoptional param": {
			req: " \r\t\n" + `{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "shouldError" : true } , "id" : 22}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"missing non-optional param: num"},"id":22}`,
		},

		"empty batch": {
			req: `[]`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"empty batch"},"id":null}`,
		},

		"single request in batch": {
			req: " \r\t\n" + `[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 } , "id" : 5}]`,
			res: `[{"jsonrpc":"2.0","result":{"doubled":10},"id":5}]`,
		},

		"multiple requests in batch": {
			req: `[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 } , "id" : 5},
					{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 } , "id" : 6}]`,
			res: `[{"jsonrpc":"2.0","result":{"doubled":10},"id":5},{"jsonrpc":"2.0","result":{"doubled":88},"id":6}]`,
		},

		"failing and successful requests mixed in a batch": {
			req: `[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 } , "id" : 5},
					{"jsonrpc" : "2.0", "method" : "fail",
					"params" : { "num" : 5 } , "id" : 7},
					{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 } , "id" : 6}]`,
			res: `[{"jsonrpc":"2.0","result":{"doubled":10},"id":5},{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method Not Found"},"id":7},{"jsonrpc":"2.0","result":{"doubled":88},"id":6}]`,
		},

		"notification": {
			req: `{"jsonrpc" : "2.0", "method" : "method","params" : { "num" : 5, "shouldError" : false, "msg": "error message" }}`,
			res: ``,
		},
		"null id is a request, not a notification": {
			req: `{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":null}`,
			res: `{"jsonrpc":"2.0","result":{"doubled":10},"id":null}`,
		},

		"null id unknown method": {
			req: `{"jsonrpc":"2.0","method":"absent","id":null}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method Not Found"},"id":null}`,
		},

		"batch with null id and notification": {
			req: `[{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":null},
					{"jsonrpc":"2.0","method":"method","params":{"num":5}}]`,
			res: `[{"jsonrpc":"2.0","result":{"doubled":10},"id":null}]`,
		},

		"nil interface result keeps the result key": {
			req: `{"jsonrpc":"2.0","method":"nilResult","id":1}`,
			res: `{"jsonrpc":"2.0","result":null,"id":1}`,
		},

		"trailing whitespace": {
			req: `{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":1}` + "\n \t\r\n",
			res: `{"jsonrpc":"2.0","result":{"doubled":10},"id":1}`,
		},

		"trailing garbage": {
			req: `{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":1} trailing`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\":\"2.0\",\"method\":\"method\",\"params\":{\"num\":5},\"id\":1} trailing\n                                                              ^\nunexpected data after the request [line 1, position 63]"},"id":null}`,
		},

		"second request after the first": {
			req: `{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":1}{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":2}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...\":\"method\",\"params\":{\"num\":5},\"id\":1}{\"jsonrpc\":\"2.0\",\"method\":\"method\",\"p...\n                                        ^\nunexpected data after the request [line 1, position 62]"},"id":null}`,
		},

		"trailing garbage after batch": {
			req: `[{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":1}] ]`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"[{\"jsonrpc\":\"2.0\",\"method\":\"method\",\"params\":{\"num\":5},\"id\":1}] ]\n                                                                ^\nunexpected data after the request [line 1, position 65]"},"id":null}`,
		},

		"unknown method notification": {
			req: `{"jsonrpc":"2.0","method":"absent"}`,
			res: ``,
		},

		"invalid params notification": {
			req: `{"jsonrpc":"2.0","method":"method","params":{}}`,
			res: ``,
		},

		"batch with failing notifications only": {
			req: `[{"jsonrpc":"2.0","method":"absent"},{"jsonrpc":"2.0","method":"method","params":{}}]`,
			res: ``,
		},

		"batch excludes failing notifications": {
			req: `[{"jsonrpc":"2.0","method":"absent"},{"jsonrpc":"2.0","method":"method","params":{}},{"jsonrpc":"2.0","method":"method","params":{"num":5},"id":5}]`,
			res: `[{"jsonrpc":"2.0","result":{"doubled":10},"id":5}]`,
		},

		"batch with notif and string id": {
			req: `[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 }},
					{"jsonrpc" : "2.0", "method" : "fail",
					"params" : { "num" : 5 } , "id" : "7"},
					{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 } , "id" : 6}]`,
			res: `[{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method Not Found"},"id":"7"},{"jsonrpc":"2.0","result":{"doubled":88},"id":6}]`,
		},

		"batch with all notifs": {
			req: `[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 }},
					{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 }}]`,
			res: ``,
		},

		"nested batch": {
			req: `[[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 5 }}],
					[{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 }}]]`,
			res: `[{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal array into Go value of type jsonrpc.Request"},"id":null},{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal array into Go value of type jsonrpc.Request"},"id":null}]`,
		},

		"no method": {
			req: `{
					"jsonrpc" : "2.0"
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"no method specified"},"id":null}`,
		},

		"number param": {
			req: `
				{
					"jsonrpc" : "2.0",
					"method" : "rpc_call",
					"params" : 44
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"params should be an array or an object"},"id":null}`,
		},

		"string param": {
			req: `
				{
					"jsonrpc" : "2.0",
					"method" : "rpc_call",
					"params" : "44"
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"params should be an array or an object"},"id":null}`,
		},

		"array id": {
			req: `
				{
					"jsonrpc" : "2.0",
					"method" : "rpc_call",
					"params" : { "malatya" : "44"},
					"id"     : [37]
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"id should be a string or an integer"},"id":null}`,
		},

		"map id": {
			req: `
				{
					"jsonrpc" : "2.0",
					"method" : "rpc_call",
					"params" : { "malatya" : "44"},
					"id"     : { "44" : "37"}
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"id should be a string or an integer"},"id":null}`,
		},

		"float id": {
			req: `
				{
					"jsonrpc" : "2.0",
					"method" : "rpc_call",
					"params" : { "malatya" : "44"},
					"id"     : 44.37
				}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"id should be a string or an integer"},"id":null}`,
		},

		"wrong param type": {
			req: `{"jsonrpc" : "2.0", "method" : "method", "params" : ["3", false, "error message"] , "id" : 3}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"json: cannot unmarshal string into Go value of type int"},"id":3}`,
		},

		"multiple versions in batch": {
			req: `[{"jsonrpc" : "1.0", "method" : "method",
					"params" : { "num" : 5 } , "id" : 5},
					{"jsonrpc" : "2.0", "method" : "method",
					"params" : { "num" : 44 } , "id" : 6}]`,
			res: `[{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"unsupported RPC request version"},"id":5},{"jsonrpc":"2.0","result":{"doubled":88},"id":6}]`,
		},

		"invalid value in struct": {
			req: `{"jsonrpc" : "2.0", "method" : "validation", "params" : [ {"A": 0} ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"Key: 'validationStruct.A' Error:Field validation for 'A' failed on the 'min' tag"},"id":1}`,
		},

		"valid value in struct": {
			req:                  `{"jsonrpc" : "2.0", "method" : "validation", "params" : [{"A": 1}], "id" : 1}`,
			res:                  `{"jsonrpc":"2.0","result":1,"id":1}`,
			checkNewRequestEvent: true,
		},

		"invalid value in struct pointer": {
			req: `{"jsonrpc" : "2.0", "method" : "validationPointer", "params" : [ {"A": 0} ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"Key: 'validationStruct.A' Error:Field validation for 'A' failed on the 'min' tag"},"id":1}`,
		},

		"valid value in struct pointer": {
			req: `{"jsonrpc" : "2.0", "method" : "validationPointer", "params" : [ {"A": 1} ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","result":1,"id":1}`,
		},

		"invalid value in slice struct": {
			req: `{"jsonrpc" : "2.0", "method" : "validationSlice", "params" : [ [{"A": 0}] ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"Key: 'validationStruct.A' Error:Field validation for 'A' failed on the 'min' tag"},"id":1}`,
		},

		"valid value in slice of struct": {
			req: `{"jsonrpc" : "2.0", "method" : "validationSlice", "params" : [[{"A": 1}]], "id" : 1}`,
			res: `{"jsonrpc":"2.0","result":1,"id":1}`,
		},

		"invalid value in map of pointer": {
			req: `{"jsonrpc" : "2.0", "method" : "validationMapPointer", "params" : [ { "notthexpectedkey" : {"A": 0}} ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"Key: 'validationStruct.A' Error:Field validation for 'A' failed on the 'min' tag"},"id":1}`,
		},

		"valid value in map of pointer": {
			req: `{"jsonrpc" : "2.0", "method" : "validationMapPointer", "params" : [ { "expectedkey" : {"A": 1}} ], "id" : 1}`,
			res: `{"jsonrpc":"2.0","result":1,"id":1}`,
		},

		"handler accepts context with array params": {
			req: `{"jsonrpc": "2.0", "method": "acceptsContext", "params": [], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"handler accepts context without params": {
			req: `{"jsonrpc": "2.0", "method": "acceptsContext","id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"handler accepts context and two params with array params": {
			req: `{"jsonrpc": "2.0", "method": "acceptsContextAndTwoParams", "params": [1, 3], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":2,"id":1}`,
		},

		"handler accepts context with named params": {
			req: `{"jsonrpc": "2.0", "method": "acceptsContext", "params": {}, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"handler accepts context and two params with named params": {
			req: `{"jsonrpc": "2.0", "method": "acceptsContextAndTwoParams", "params": {"b": 3, "a": 1}, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":2,"id":1}`,
		},
		// spec tests

		"rpc call with positional parameters 1": {
			req: `{"jsonrpc": "2.0", "method": "subtract", "params": [42, 23], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":19,"id":1}`,
		},

		"rpc call with positional parameters 2": {
			req: `{"jsonrpc": "2.0", "method": "subtract", "params": [23, 42], "id": 2}`,
			res: `{"jsonrpc":"2.0","result":-19,"id":2}`,
		},

		"rpc call with named parameters 1": {
			req: `{"jsonrpc": "2.0", "method": "subtract", "params": {"subtrahend": 23, "minuend": 42}, "id": 3}`,
			res: `{"jsonrpc":"2.0","result":19,"id":3}`,
		},

		"rpc call with named parameters 2": {
			req: `{"jsonrpc": "2.0", "method": "subtract", "params": {"minuend": 42, "subtrahend": 23}, "id": 4}`,
			res: `{"jsonrpc":"2.0","result":19,"id":4}`,
		},

		"notif 1": {
			req: `{"jsonrpc": "2.0", "method": "update", "params": [1,2,3,4,5]}`,
			res: ``,
		},

		"notif 2": {
			req: `{"jsonrpc": "2.0", "method": "foobar"}`,
			res: ``,
		},

		"method not found": {
			req: `{"jsonrpc": "2.0", "method": "notfound", "id": "1"}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32601,"message":"Method Not Found"},"id":"1"}`,
		},

		"rpc call with an invalid Batch (but not empty)": {
			req: `[1]`,
			res: `[{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal number into Go value of type jsonrpc.Request"},"id":null}]`,
		},

		"rpc call with invalid Batch": {
			req: `[1,2,3]`,
			res: `[{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal number into Go value of type jsonrpc.Request"},"id":null},{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal number into Go value of type jsonrpc.Request"},"id":null},{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"json: cannot unmarshal number into Go value of type jsonrpc.Request"},"id":null}]`,
		},

		"fails internally": {
			req:              `{"jsonrpc": "2.0", "method": "errorsInternally", "params": {}, "id": 1}`,
			res:              `{"jsonrpc":"2.0","error":{"code":-32603,"message":"Internal error"},"id":1}`,
			checkFailedEvent: true,
		},

		"empty optional param": {
			req: `{"jsonrpc": "2.0", "method": "singleOptionalParam", "params": {}, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"null optional param": {
			req: `{"jsonrpc": "2.0", "method": "singleOptionalParam", "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"empty multiple optional params": {
			req: `{"jsonrpc": "2.0", "method": "multipleOptionalParams", "params": {"param1": 1, "param2": [2, 3]}, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"empty multiple optional positional params": {
			req: `{"jsonrpc": "2.0", "method": "multipleOptionalParams", "params": [1, [2, 3]], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"null params": {
			req: `{"jsonrpc": "2.0", "method": "singleOptionalParam", "params": null, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":0,"id":1}`,
		},

		"null params with a required param": {
			req: `{"jsonrpc": "2.0", "method": "method", "params": null, "id": 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"missing required params: num"},"id":1}`,
		},

		"positional param keeps its bytes": {
			req: `{"jsonrpc": "2.0", "method": "raw", "params": [{"b":1,"a":2.50}], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":"{\"b\":1,\"a\":2.50}","id":1}`,
		},

		"named param keeps its bytes": {
			req: `{"jsonrpc": "2.0", "method": "raw", "params": {"param": {"b":1,"a":2.50}}, "id": 1}`,
			res: `{"jsonrpc":"2.0","result":"{\"b\":1,\"a\":2.50}","id":1}`,
		},

		"param that only v1 accepts": {
			req: `{"jsonrpc": "2.0", "method": "caseClash", "params": [{"Foo": 7}], "id": 1}`,
			res: `{"jsonrpc":"2.0","result":7,"id":1}`,
		},

		"param unmarshal method error is returned as is": {
			req: `{"jsonrpc": "2.0", "method": "rejecting", "params": ["foo"], "id": 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"unknown block tag 'foo'"},"id":1}`,
		},

		"junk + valid params": {
			req: `{"jsonrpc": "2.0", "method": "multipleOptionalParams", "params": {"param1": 1, "param2": [2, 3], "junk": "junk"}, "id": 1}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32602,"message":"Invalid Params","data":"unexpected params: junk"},"id":1}`,
		},
	}

	for desc, test := range tests {
		t.Run(desc, func(t *testing.T) {
			oldNewRequestEventCount := len(listener.OnNewRequestLogs)
			oldRequestFailedEventCount := len(listener.OnRequestFailedCalls)
			oldRequestHandledCalls := len(listener.OnRequestHandledCalls)

			res, httpHeader, err := server.HandleReader(t.Context(), strings.NewReader(test.req))
			require.NoError(t, err)
			assert.NotNil(t, httpHeader)

			// tests that have an empty response cannot be parsed into a json
			if test.res != "" {
				assert.JSONEq(t, test.res, string(res))
			} else {
				assert.Equal(t, test.res, string(res))
			}

			if test.checkNewRequestEvent {
				assert.Greater(t, len(listener.OnNewRequestLogs), oldNewRequestEventCount)
				if !test.checkFailedEvent {
					assert.Greater(t, len(listener.OnRequestHandledCalls), oldRequestHandledCalls)
				}
			}
			if test.checkFailedEvent {
				assert.Greater(t, len(listener.OnRequestFailedCalls), oldRequestFailedEventCount)
			}
		})
	}
}

func TestServerWithDisabledBatchRequests(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())

	err := server.RegisterMethods(
		jsonrpc.Method{
			Name:   "identity",
			Params: []jsonrpc.Parameter{{Name: "num"}},
			Handler: func(num *int) (int, *jsonrpc.Error) {
				return *num, nil
			},
		},
	)
	require.NoError(t, err)

	// batch requests work by default
	const batchedRequest = `[
		{
			"jsonrpc": "2.0",
			"method": "identity",
			"params": { "num": 3 },
			"id": 1
		},
		{
			"jsonrpc": "2.0",
			"method": "identity",
			"params": { "num": 7 },
			"id": 2
		}
	]`
	const batchedResponse = `[
		{
			"jsonrpc": "2.0",
			"result": 3,
			"id": 1
		},
		{
			"jsonrpc": "2.0",
			"result": 7,
			"id": 2
		}
	]`
	resp, _, err := server.HandleReader(t.Context(), strings.NewReader(batchedRequest))
	require.NoError(t, err)
	assert.JSONEq(t, batchedResponse, string(resp))

	// batch requests stop working when explicitly disabled
	server.DisableBatchRequests(true)
	resp, _, err = server.HandleReader(t.Context(), strings.NewReader(batchedRequest))
	require.NoError(t, err)

	const invalidResponse = `{
		"jsonrpc": "2.0",
		"error": {
			"code": -32600,
			"message": "Invalid Request",
			"data": "batch requests are disabled"
		},
		"id": null
	}`
	assert.JSONEq(t, invalidResponse, string(resp))
}

func TestInvalidRequestErrorCodeSingleAndBatch(t *testing.T) {
	const request = `{"jsonrpc":"2.0","method":1,"params":"bar"}`
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())

	type errorResponse struct {
		Error *jsonrpc.Error  `json:"error"`
		ID    json.RawMessage `json:"id"`
	}

	singleBody, _, err := server.HandleReader(t.Context(), strings.NewReader(request))
	require.NoError(t, err)
	var single errorResponse
	require.NoError(t, json.Unmarshal(singleBody, &single))
	require.NotNil(t, single.Error)
	assert.Equal(t, jsonrpc.InvalidRequest, single.Error.Code, "single request")
	assert.Equal(t, "null", string(single.ID), "single request")

	batchBody, _, err := server.HandleReader(t.Context(), strings.NewReader("["+request+"]"))
	require.NoError(t, err)
	var batch []errorResponse
	require.NoError(t, json.Unmarshal(batchBody, &batch))
	require.Len(t, batch, 1)
	require.NotNil(t, batch[0].Error)
	assert.Equal(t, jsonrpc.InvalidRequest, batch[0].Error.Code, "batch element")
	assert.Equal(t, "null", string(batch[0].ID), "batch element")
}

var benchHandleR http.Header

func BenchmarkHandle(b *testing.B) {
	listener := CountingEventListener{}
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger()).
		WithValidator(validator.New()).
		WithListener(&listener)
	require.NoError(b, server.RegisterMethods(jsonrpc.Method{
		Name:    "bench",
		Handler: func() (int, *jsonrpc.Error) { return 0, nil },
	}))

	const request = `{"jsonrpc":"2.0","id":1,"method":"bench"}`
	var header http.Header
	var err error

	for b.Loop() {
		_, header, err = server.HandleReader(b.Context(), strings.NewReader(request))
		require.NoError(b, err)
		require.NotNil(b, header)
	}
	benchHandleR = header
}

func BenchmarkHandleParams(b *testing.B) {
	type blockID struct {
		Number uint64 `json:"block_number"`
	}
	type eventFilter struct {
		From      blockID    `json:"from_block"`
		To        string     `json:"to_block"`
		Address   string     `json:"address"`
		Keys      [][]string `json:"keys"`
		ChunkSize uint64     `json:"chunk_size"`
	}
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger()).
		WithValidator(validator.New())
	require.NoError(b, server.RegisterMethods(jsonrpc.Method{
		Name:    "events",
		Params:  []jsonrpc.Parameter{{Name: "filter"}},
		Handler: func(filter eventFilter) (uint64, *jsonrpc.Error) { return filter.ChunkSize, nil },
	}))

	const request = `{"jsonrpc":"2.0","id":1,"method":"events","params":[{` +
		`"from_block":{"block_number":123456},"to_block":"latest",` +
		`"address":"0x49d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7",` +
		`"keys":[["0x99cd8bde557814842a3121e8ddfd433a539b8c9f14bf31ebf108d12e6196e9"]],` +
		`"chunk_size":100}]}`
	var err error
	for b.Loop() {
		_, _, err = server.HandleReader(b.Context(), strings.NewReader(request))
		require.NoError(b, err)
	}
}

// BenchmarkHandleLargeRequest measures large bodies (up to the 10MB request
// limit), where the TeeReader copy scales with the input size.
func BenchmarkHandleLargeRequest(b *testing.B) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger()).WithValidator(validator.New())
	require.NoError(b, server.RegisterMethods(jsonrpc.Method{
		Name:    "echo",
		Params:  []jsonrpc.Parameter{{Name: "data"}},
		Handler: func(data string) (int, *jsonrpc.Error) { return len(data), nil },
	}))

	sizes := []struct {
		name  string
		bytes int
	}{
		{"1MB", 1 << 20},
		{"10MB", 10 << 20},
	}
	for _, size := range sizes {
		b.Run(size.name, func(b *testing.B) {
			request := `{"jsonrpc":"2.0","method":"echo","params":["` + strings.Repeat("a", size.bytes) + `"],"id":1}`
			b.SetBytes(int64(len(request)))
			b.ResetTimer()
			var err error
			for b.Loop() {
				_, _, err = server.HandleReader(b.Context(), strings.NewReader(request))
				require.NoError(b, err)
			}
		})
	}
}

// BenchmarkHandleLargeInvalidRequest measures the cost of handling an early
// request type mismatch followed by a large, syntactically valid value.
func BenchmarkHandleLargeInvalidRequest(b *testing.B) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	request := `{"jsonrpc":"2.0","method":1,"params":["` + strings.Repeat("a", 1<<20) + `"],"id":1}`
	b.ReportAllocs()

	for b.Loop() {
		_, _, err := server.HandleReader(b.Context(), strings.NewReader(request))
		require.NoError(b, err)
	}
}

func TestCannotWriteToConnInHandler(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	require.NoError(t, server.RegisterMethods(jsonrpc.Method{
		Name: "test",
		Handler: func(ctx context.Context) (int, *jsonrpc.Error) {
			w, ok := jsonrpc.ConnFromContext(ctx)
			require.False(t, ok)
			require.Nil(t, w)
			return 0, nil
		},
	}))
	res, header, err := server.HandleReader(t.Context(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"test"}`))
	require.NoError(t, err)
	require.Equal(t, `{"jsonrpc":"2.0","result":0,"id":1}`, string(res))
	require.NotNil(t, header)
}

func TestHandleReaderReadError(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	body := io.MultiReader(
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"test"}`),
		iotest.ErrReader(errors.New("connection reset")),
	)
	res, _, err := server.HandleReader(t.Context(), body)
	require.NoError(t, err)
	require.Equal(t, `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"jsontext: read error: connection reset"},"id":null}`, string(res))
}

// stallReader returns (0, nil) before each read of the underlying reader
type stallReader struct {
	r       io.Reader
	stalled bool
}

func (s *stallReader) Read(p []byte) (int, error) {
	if s.stalled = !s.stalled; s.stalled {
		return 0, nil
	}
	return s.r.Read(p)
}

func TestHandleReaderTrailingData(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	require.NoError(t, server.RegisterMethods(jsonrpc.Method{
		Name:    "test",
		Handler: func() (int, *jsonrpc.Error) { return 1, nil },
	}))
	req := `{"jsonrpc":"2.0","id":1,"method":"test"}`
	padding := strings.Repeat(" ", 300)

	t.Run("empty reads are not trailing data", func(t *testing.T) {
		body := &stallReader{r: iotest.OneByteReader(strings.NewReader(req + padding))}
		res, _, err := server.HandleReader(t.Context(), body)
		require.NoError(t, err)
		require.Equal(t, `{"jsonrpc":"2.0","result":1,"id":1}`, string(res))
	})

	t.Run("offset spans buffer chunks", func(t *testing.T) {
		res, _, err := server.HandleReader(t.Context(), strings.NewReader(req+padding+"x"))
		require.NoError(t, err)
		require.Contains(t, string(res), fmt.Sprintf(
			"unexpected data after the request [line 1, position %d]", len(req)+len(padding)+1))
	})
}

type fakeConn struct {
	ctx context.Context
}

// messageConn hands the server one whole message to read and a connection to
// write on, as the websocket transport does
type messageConn struct {
	io.Reader
	io.Writer
}

func (messageConn) TryAcquireSubscription() bool { return true }

func (messageConn) ReleaseSubscription() {}

func (fc *fakeConn) Write(p []byte) (int, error) {
	return 0, nil
}

func (fc *fakeConn) Equal(other jsonrpc.Conn) bool {
	return false
}

func (fc *fakeConn) Context() context.Context {
	return fc.ctx
}

func (fc *fakeConn) TryAcquireSubscription() bool { return true }

func (fc *fakeConn) ReleaseSubscription() {}

func TestWriteToConnInHandler(t *testing.T) {
	testBytes := "written from handler"
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	wg := conc.NewWaitGroup()
	t.Cleanup(wg.Wait)
	require.NoError(t, server.RegisterMethods(jsonrpc.Method{
		Name: "test",
		Handler: func(ctx context.Context) (int, *jsonrpc.Error) {
			w, ok := jsonrpc.ConnFromContext(ctx)
			require.True(t, ok)
			wg.Go(func() {
				n, err := w.Write([]byte(testBytes))
				require.NoError(t, err)
				require.Equal(t, len(testBytes), n)
				require.True(t, w.Equal(w)) //nolint:gocritic
				require.False(t, w.Equal(&fakeConn{}))
			})
			return 0, nil
		},
	}))

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		require.NoError(t, serverConn.Close())
		require.NoError(t, clientConn.Close())
	})

	wg.Go(func() {
		err := server.HandleReadWriter(t.Context(), 0, messageConn{strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"test","params":[]}`), serverConn})
		require.NoError(t, err)
	})

	initialResp := `{"jsonrpc":"2.0","result":0,"id":1}`
	require.Equal(t, initialResp, read(t, clientConn, len(initialResp)))
	require.Equal(t, testBytes, read(t, clientConn, len(testBytes)))
}

func TestWriteToClosedConnInHandler(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	wg := conc.NewWaitGroup()
	t.Cleanup(wg.Wait)
	require.NoError(t, server.RegisterMethods(jsonrpc.Method{
		Name: "test",
		Handler: func(ctx context.Context) (int, *jsonrpc.Error) {
			w, ok := jsonrpc.ConnFromContext(ctx)
			require.True(t, ok)
			wg.Go(func() {
				for range 3 {
					_, err := w.Write([]byte("test"))
					require.ErrorIs(t, err, io.ErrClosedPipe)
					require.ErrorContains(t, err, "there was an error while writing the initial response")
				}
			})
			return 0, nil
		},
	}))

	serverConn, clientConn := net.Pipe()
	t.Cleanup(func() {
		require.NoError(t, serverConn.Close())
		// We close clientConn early.
	})

	require.NoError(t, clientConn.Close())

	wg.Go(func() {
		err := server.HandleReadWriter(t.Context(), 0, messageConn{strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"test","params":[]}`), serverConn})
		require.ErrorIs(t, err, io.ErrClosedPipe)
	})
}

func TestRequest_MarshalLogObject(t *testing.T) {
	tests := map[string]struct {
		req  *jsonrpc.Request
		want map[string]any
	}{
		"full request": {
			req: &jsonrpc.Request{
				Version: "2.0",
				Method:  "starknet_getBlockWithTxs",
				Params:  json.RawMessage(`["latest"]`),
				ID:      json.RawMessage("1"),
			},
			want: map[string]any{
				"jsonrpc": "2.0",
				"method":  "starknet_getBlockWithTxs",
				"id":      json.RawMessage("1"),
				"params":  json.RawMessage(`["latest"]`),
			},
		},
		"nil id and params omitted": {
			req: &jsonrpc.Request{
				Version: "2.0",
				Method:  "ping",
			},
			want: map[string]any{
				"jsonrpc": "2.0",
				"method":  "ping",
			},
		},
		"string id": {
			req: &jsonrpc.Request{
				Version: "2.0",
				Method:  "ping",
				ID:      json.RawMessage(`"abc"`),
			},
			want: map[string]any{
				"jsonrpc": "2.0",
				"method":  "ping",
				"id":      json.RawMessage(`"abc"`),
			},
		},
		"method with control chars is sanitised": {
			req: &jsonrpc.Request{
				Version: "2.0",
				Method:  "evil\nINJECTED\r\tmethod",
			},
			want: map[string]any{
				"jsonrpc": "2.0",
				"method":  "evilINJECTED\tmethod",
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			enc := zapcore.NewMapObjectEncoder()
			require.NoError(t, tc.req.MarshalLogObject(enc))
			assert.Equal(t, tc.want, enc.Fields)
		})
	}
}

func read(t *testing.T, c io.Reader, length int) string {
	got := make([]byte, length)
	_, err := c.Read(got)
	require.NoError(t, err)
	return string(got)
}

func TestBatchElementLimit(t *testing.T) {
	newServer := func(t *testing.T, limit int) (*jsonrpc.Server, *atomic.Int64) {
		var calls atomic.Int64
		server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(8), log.NewNopZapLogger()).WithMaxBatchElements(limit)
		require.NoError(t, server.RegisterMethods(jsonrpc.Method{
			Name: "count",
			Handler: func() (int, *jsonrpc.Error) {
				calls.Add(1)
				return 1, nil
			},
		}))
		return server, &calls
	}

	batchOf := func(n int) string {
		elems := make([]string, n)
		for i := range elems {
			elems[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"count"}`, i+1)
		}
		return "[" + strings.Join(elems, ",") + "]"
	}

	t.Run("a batch over the limit is rejected whole", func(t *testing.T) {
		server, calls := newServer(t, 3)
		res, _, err := server.HandleReader(t.Context(), strings.NewReader(batchOf(4)))
		require.NoError(t, err)

		var got struct {
			Error *jsonrpc.Error `json:"error"`
		}
		require.NoError(t, json.Unmarshal(res, &got))
		require.NotNil(t, got.Error)
		assert.Equal(t, jsonrpc.InvalidRequest, got.Error.Code)
		assert.Equal(t, "batch too large: 4 elements, the limit is 3", got.Error.Data)

		assert.Zero(t, calls.Load())
	})

	t.Run("a batch exactly at the limit is accepted", func(t *testing.T) {
		server, calls := newServer(t, 3)
		res, _, err := server.HandleReader(t.Context(), strings.NewReader(batchOf(3)))
		require.NoError(t, err)

		var out []json.RawMessage
		require.NoError(t, json.Unmarshal(res, &out))
		assert.Len(t, out, 3)
		assert.Equal(t, int64(3), calls.Load())
	})

	t.Run("zero disables the limit", func(t *testing.T) {
		const n = 1050
		server, _ := newServer(t, 0)
		res, _, err := server.HandleReader(t.Context(), strings.NewReader(batchOf(n)))
		require.NoError(t, err)

		var out []json.RawMessage
		require.NoError(t, json.Unmarshal(res, &out))
		assert.Len(t, out, n)
	})
}

func TestBatchResponseSizeLimit(t *testing.T) {
	const payload = 512

	newServer := func(t *testing.T, workers, limit int) *jsonrpc.Server {
		server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(workers), log.NewNopZapLogger()).
			WithMaxBatchElements(0).
			WithMaxBatchResponseBytes(limit)
		require.NoError(t, server.RegisterMethods(jsonrpc.Method{
			Name: "big",
			Handler: func() (string, *jsonrpc.Error) {
				return strings.Repeat("a", payload), nil
			},
		}))
		return server
	}

	batchOf := func(n int) string {
		elems := make([]string, n)
		for i := range elems {
			elems[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"big"}`, i+1)
		}
		return "[" + strings.Join(elems, ",") + "]"
	}

	t.Run("under the cap returns every response", func(t *testing.T) {
		res, _, err := newServer(t, 1, 64*1024).
			HandleReader(t.Context(), strings.NewReader(batchOf(4)))
		require.NoError(t, err)

		var out []json.RawMessage
		require.NoError(t, json.Unmarshal(res, &out))
		assert.Len(t, out, 4)
	})

	t.Run("crossing the cap stops the batch but answers every id", func(t *testing.T) {
		const batch = 64
		res, _, err := newServer(t, 1, 2*(payload+64)).
			HandleReader(t.Context(), strings.NewReader(batchOf(batch)))
		require.NoError(t, err)

		var out []struct {
			Result string         `json:"result"`
			Error  *jsonrpc.Error `json:"error"`
			ID     int            `json:"id"`
		}
		require.NoError(t, json.Unmarshal(res, &out))
		require.Len(t, out, batch, "no id may be left silent")

		ids := make([]int, 0, len(out))
		ran := 0
		for _, elem := range out {
			ids = append(ids, elem.ID)
			if elem.Error == nil {
				ran++
				continue
			}
			assert.Equal(t, jsonrpc.ResponseTooLarge, elem.Error.Code)
		}
		assert.GreaterOrEqual(t, ran, 3)
		assert.Less(t, ran, batch, "the rest of the batch must not run")

		want := make([]int, batch)
		for i := range want {
			want[i] = i + 1
		}
		assert.ElementsMatch(t, want, ids, "every id answered exactly once")
	})

	t.Run("crossing the cap concurrently still answers every id once", func(t *testing.T) {
		const batch = 64
		res, _, err := newServer(t, 16, 2*(payload+64)).
			HandleReader(t.Context(), strings.NewReader(batchOf(batch)))
		require.NoError(t, err)

		var out []struct {
			Error *jsonrpc.Error `json:"error"`
			ID    int            `json:"id"`
		}
		require.NoError(t, json.Unmarshal(res, &out))
		require.Len(t, out, batch, "no id may be left silent")

		ids := make([]int, 0, len(out))
		ran := 0
		for _, elem := range out {
			ids = append(ids, elem.ID)
			if elem.Error == nil {
				ran++
				continue
			}
			assert.Equal(t, jsonrpc.ResponseTooLarge, elem.Error.Code)
		}
		assert.NotZero(t, ran, "the calls that ran keep their results")
		assert.Less(t, ran, batch, "the rest of the batch must not run")

		want := make([]int, batch)
		for i := range want {
			want[i] = i + 1
		}
		assert.ElementsMatch(t, want, ids, "every id answered exactly once")
	})

	t.Run("zero disables the cap", func(t *testing.T) {
		const batch = 64
		res, _, err := newServer(t, 1, 0).
			HandleReader(t.Context(), strings.NewReader(batchOf(batch)))
		require.NoError(t, err)

		var out []struct {
			Error *jsonrpc.Error `json:"error"`
		}
		require.NoError(t, json.Unmarshal(res, &out))
		require.Len(t, out, batch)
		for _, elem := range out {
			assert.Nil(t, elem.Error)
		}
	})
}

func TestBatchArrayIsByteIdenticalToJSONMarshal(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	require.NoError(t, server.RegisterMethods(jsonrpc.Method{
		Name:    "echo",
		Params:  []jsonrpc.Parameter{{Name: "data"}},
		Handler: func(data string) (string, *jsonrpc.Error) { return data, nil },
	}))

	payloads := []string{
		"<script>a && b</script>",
		"line\u2028sep\u2029par",
		`quote " backslash \`,
		"",
	}

	elements := make([]string, len(payloads))
	for i, payload := range payloads {
		params, err := json.Marshal([]string{payload})
		require.NoError(t, err)
		elements[i] = fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"echo","params":%s}`, i+1, params)
	}

	body, _, err := server.HandleReader(t.Context(), strings.NewReader("["+strings.Join(elements, ",")+"]"))
	require.NoError(t, err)

	var got []json.RawMessage
	require.NoError(t, json.Unmarshal(body, &got))
	require.Len(t, got, len(payloads))

	want, err := json.Marshal(got)
	require.NoError(t, err)
	assert.Equal(t, string(want), string(body))
}
