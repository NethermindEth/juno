package jsonrpc_test

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/NethermindEth/juno/jsonrpc"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var parseErrorTests = map[string]struct {
	req string
	res string
}{
	"invalid json": {
		req: `{]`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{]\n ^\nunexpected ']', expected a string key or '}' [line 1, position 2]"},"id":null}`,
	},

	"invalid json batch path": {
		req: `[{]`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"[{]\n  ^\nunexpected ']', expected a string key or '}' [line 1, position 3]"},"id":null}`,
	},

	"invalid UTF-8 counts replacement runes": {
		req: `{"jsonrpc":"2.0","method":"x","p":"` + "\xa3\xa3\xa3" + `","id":@}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\":\"2.0\",\"method\":\"x\",\"p\":\"���\",\"id\":@}\n                                             ^\nunexpected '@', expected a value [line 1, position 46]"},"id":null}`,
	},

	"missing closing brace": {
		req: `{"jsonrpc": "2.0", "method": "method", "id": 1`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": \"2.0\", \"method\": \"method\", \"id\": 1\n                                              ^\nunexpected end of input [line 1, position 47]"},"id":null}`,
	},

	"leading blank line keeps line number": {
		req: "\n{]",
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"\n{]\n ^\nunexpected ']', expected a string key or '}' [line 2, position 2]"},"id":null}`,
	},

	"trailing comma in object": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_blockNumber",
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_blockNumber\",\n}\n^\nunexpected trailing comma before '}' [line 4, position 1]"},"id":null}`,
	},

	"trailing comma with whitespace": {
		req: `{"jsonrpc": "2.0", "method": "starknet_blockNumber", }`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": \"2.0\", \"method\": \"starknet_blockNumber\", }\n                                                     ^\nunexpected trailing comma before '}' [line 1, position 54]"},"id":null}`,
	},

	"empty input": {
		req: ``,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"\n^\nunexpected end of input [line 1, position 1]"},"id":null}`,
	},

	"trailing comma in array": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "params": ["0x1", "0x2",],
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_call\",\n  \"params\": [\"0x1\", \"0x2\",],\n                          ^\nunexpected trailing comma before ']' [line 4, position 27]"},"id":null}`,
	},

	"unexpected token expecting value": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_chainId",
  "id": @
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_chainId\",\n  \"id\": @\n        ^\nunexpected '@', expected a value [line 4, position 9]"},"id":null}`,
	},

	"missing comma between array elements": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "params": ["0x1" "0x2"],
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_call\",\n  \"params\": [\"0x1\" \"0x2\"],\n                   ^\nunexpected '\"', expected ',' or ']' [line 4, position 20]"},"id":null}`,
	},

	"param type mismatch": {
		req: `{"jsonrpc": 5, "method": "x", "id": 1}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"{\"jsonrpc\": 5, \"method\": \"x\", \"id\": 1}\n            ^\nfield \"jsonrpc\" should be string, got number [line 1, position 13]"},"id":null}`,
	},

	"type mismatch in a nested value": {
		req: `{"jsonrpc": "2.0", "method": {"name": ["x", {"y": null}]}, "id": 1}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"{\"jsonrpc\": \"2.0\", \"method\": {\"name\": [\"x\", {\"y\": null}]}, \"id\": 1}\n                             ^\nfield \"method\" should be string, got object [line 1, position 30]"},"id":null}`,
	},

	"invalid json after a type mismatch": {
		req: `{"jsonrpc": 5, "method": "x", "id": @}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": 5, \"method\": \"x\", \"id\": @}\n                                    ^\nunexpected '@', expected a value [line 1, position 37]"},"id":null}`,
	},

	"missing closing brace after a type mismatch": {
		req: `{"jsonrpc": 5, "method": "x", "id": 1`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": 5, \"method\": \"x\", \"id\": 1\n                                     ^\nunexpected end of input [line 1, position 38]"},"id":null}`,
	},

	"trailing data after a type mismatch": {
		req: `{"jsonrpc": 5, "method": "x", "id": 1} trailing`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": 5, \"method\": \"x\", \"id\": 1} trailing\n                                       ^\nunexpected data after the request [line 1, position 40]"},"id":null}`,
	},

	"type mismatch keeps the marker when the request outgrows the window": {
		req: `{"jsonrpc": 5, "method": "x", "params": [` + strings.Repeat(`"0x1", `, 200) + `"0x2"], "id": 1}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"{\"jsonrpc\": 5, \"method\": \"x\", \"params\": [\"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\"...\n            ^\nfield \"jsonrpc\" should be string, got number [line 1, position 13]"},"id":null}`,
	},

	"type mismatch behind the captured window drops the position and marker": {
		req: `{"jsonrpc": ` + strings.Repeat("1", 600) + `, "method": "x", "id": 1}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"field \"jsonrpc\" should be string, got number"},"id":null}`,
	},

	"syntax error behind the captured window drops the position and marker": {
		req: `{"jsonrpc": "2.0", "params": [` + strings.Repeat(`"0x1", `, 400) + ` @ ` + strings.Repeat(`"0x1", `, 400) + `"0x2"]}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"invalid character '@' at start of value"},"id":null}`,
	},

	"long line is windowed": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "params": {"calldata": [` + strings.Repeat(`"0x1", `, 20) + `"0x2"] z},
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_call\",\n... \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x1\", \"0x2\"] z},\n                                                                          ^\nunexpected 'z', expected ',' or '}' [line 4, position 174]"},"id":null}`,
	},

	"error at start of long line": {
		req: `{@"jsonrpc": "2.0", "method": "starknet_estimateFee", "params": [` + strings.Repeat(`"0xdeadbeef", `, 20) + `"0x0"]}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{@\"jsonrpc\": \"2.0\", \"method\": \"starknet_estimateFee\", \"params\": [\"0xdeadbe...\n ^\nunexpected '@', expected a string key or '}' [line 1, position 2]"},"id":null}`,
	},

	"top-level type mismatch": {
		req: `5`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"5\n^\nexpected a JSON object, got number [line 1, position 1]"},"id":null}`,
	},

	"untranslatable syntax error": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_syncing",
  "params": truX
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_syncing\",\n  \"params\": truX\n               ^\ninvalid character 'X' in literal true (expecting 'e') [line 4, position 16]"},"id":null}`,
	},

	"error on a middle line": {
		req: "{\n\"a\" 1\n}",
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n\"a\" 1\n    ^\nunexpected '1', expected ':' [line 2, position 5]"},"id":null}`,
	},

	"multiline starknet request with missing comma": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_getStorageAt",
  "params": ["0x4c5772d", "0x206f38f" "latest"],
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_getStorageAt\",\n  \"params\": [\"0x4c5772d\", \"0x206f38f\" \"latest\"],\n                                      ^\nunexpected '\"', expected ',' or ']' [line 4, position 39]"},"id":null}`,
	},

	"error past the captured window": {
		req: "[\n" + strings.Repeat("\"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7\",\n", 40) + "\"0xbad\" \"0x1\"\n]",
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"\"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7\",\n\"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7\",\n\"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7\",\n\"0xbad\" \"0x1\"\n        ^\nunexpected '\"', expected ',' or ']' [line 42, position 9]"},"id":null}`,
	},

	"oversized single-line input keeps only the trailing window": {
		req: `{"jsonrpc": "2.0", "method": "starknet_call", "params": [` + strings.Repeat(`"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7", `, 10) + `"0xbad" @]}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7\", \"0xbad\" @]}\n                                                                          ^\nunexpected '@', expected ',' or ']' [line 1, position 766]"},"id":null}`,
	},

	"context is capped at three lines within the window": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "params": {
    "contract_address": "0x04c5772d",
    "entry_point_selector": "0x0206f38f"
    "calldata": []
  },
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"  \"params\": {\n    \"contract_address\": \"0x04c5772d\",\n    \"entry_point_selector\": \"0x0206f38f\"\n    \"calldata\": []\n    ^\nunexpected '\"', expected ',' or '}' [line 7, position 5]"},"id":null}`,
	},

	"long line is windowed on both sides": {
		req: `{"jsonrpc": "2.0", "method": "starknet_getStorageAt", "params": {"contract_address": "0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7" @ "key": "0x02f0b3c5710379609eb5495f1ecd348cb28167711b73609fe565a72734550354"}, "id": 1}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...84644ddd6b96f7c741b1562b82f9e004dc7\" @ \"key\": \"0x02f0b3c5710379609eb5495f1...\n                                        ^\nunexpected '@', expected ',' or '}' [line 1, position 155]"},"id":null}`,
	},

	"long preceding context line is windowed": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "params": ["0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7", "0x02f0b3c5710379609eb5495f1ecd348cb28167711b73609fe565a72734550354", "latest"]
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_call\",\n  \"params\": [\"0x049d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e...\n  \"id\": 1\n  ^\nunexpected '\"', expected ',' or '}' [line 5, position 3]"},"id":null}`,
	},

	"oversized line drops all preceding context": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_estimateFee",
  "params": {"request": [{"calldata": [` + strings.Repeat(`"0xdeadbeef", `, 40) + `"0x0"]}]}
  "id": 1
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"  \"id\": 1\n  ^\nunexpected '\"', expected ',' or '}' [line 5, position 3]"},"id":null}`,
	},

	"column counts runes not bytes": {
		req: `{
  "jsonrpc": "2.0",
  "method": "starknet_call",
  "👍": @
}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\n  \"jsonrpc\": \"2.0\",\n  \"method\": \"starknet_call\",\n  \"👍\": @\n       ^\nunexpected '@', expected a value [line 4, position 8]"},"id":null}`,
	},

	"rpc call with invalid JSON": {
		req: `{"jsonrpc": "2.0", "method": "foobar, "params": "bar", "baz]`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"{\"jsonrpc\": \"2.0\", \"method\": \"foobar, \"params\": \"bar\", \"baz]\n                                       ^\nunexpected 'p', expected ',' or '}' [line 1, position 40]"},"id":null}`,
	},

	"rpc call with invalid Request object": {
		req: `{"jsonrpc": "2.0", "method": 1, "params": "bar"}`,
		res: `{"jsonrpc":"2.0","error":{"code":-32600,"message":"Invalid Request","data":"{\"jsonrpc\": \"2.0\", \"method\": 1, \"params\": \"bar\"}\n                             ^\nfield \"method\" should be string, got number [line 1, position 30]"},"id":null}`,
	},

	"rpc call Batch, invalid JSON:": {
		req: `[
  {"jsonrpc": "2.0", "method": "sum", "params": [1,2,4], "id": "1"},
  {"jsonrpc": "2.0", "method"
]`,
		res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"[\n  {\"jsonrpc\": \"2.0\", \"method\": \"sum\", \"params\": [1,2,4], \"id\": \"1\"},\n  {\"jsonrpc\": \"2.0\", \"method\"\n]\n^\nunexpected ']', expected ':' [line 4, position 1]"},"id":null}`,
	},
}

type maxChunkReader struct {
	io.Reader
	size int
}

func (r *maxChunkReader) Read(p []byte) (int, error) {
	return r.Reader.Read(p[:min(len(p), r.size)])
}

func TestHandleParseError(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	for desc, test := range parseErrorTests {
		t.Run(desc, func(t *testing.T) {
			reader := strings.NewReader(test.req)
			res, httpHeader, err := server.HandleReader(t.Context(), reader)
			require.NoError(t, err)
			assert.NotNil(t, httpHeader)
			assert.JSONEq(t, test.res, string(res))
		})
	}
}

func TestHandleParseErrorChunked(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	cases := map[string]struct {
		req string
		res string
	}{
		"oversized unicode line keeps absolute column and relative marker": {
			req: `{"jsonrpc":"2.0","method":"x","padding":"` + strings.Repeat("👍", 160) + `","id":@` + strings.Repeat("x", 96) + `}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍\",\"id\":@xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx...\n                                        ^\nunexpected '@', expected a value [line 1, position 209]"},"id":null}`,
		},

		"oversized mixed-width line counts rune starts across words": {
			req: `{"jsonrpc":"2.0","method":"x","padding":"` + strings.Repeat("aé€👍", 80) + `","id":@` + strings.Repeat("x", 96) + `}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...€👍aé€👍aé€👍aé€👍aé€👍aé€👍aé€👍aé€👍\",\"id\":@xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx...\n                                        ^\nunexpected '@', expected a value [line 1, position 369]"},"id":null}`,
		},

		"discarded newline resets the absolute column prefix": {
			req: strings.Repeat(" ", 600) + "\n" + `{"padding":"` + strings.Repeat("👍", 160) + `","id":@` + strings.Repeat("x", 96) + `}`,
			res: `{"jsonrpc":"2.0","error":{"code":-32700,"message":"Parse error","data":"...👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍👍\",\"id\":@xxxxxxxxxx\n                                                                  ^\nunexpected '@', expected a value [line 2, position 180]"},"id":null}`,
		},
	}

	for desc, test := range cases {
		t.Run(desc, func(t *testing.T) {
			reader := &maxChunkReader{Reader: strings.NewReader(test.req), size: 127}
			res, httpHeader, err := server.HandleReader(t.Context(), reader)
			require.NoError(t, err)
			assert.NotNil(t, httpHeader)
			assert.JSONEq(t, test.res, string(res))
		})
	}
}

func TestHandleParseErrorLargeChunks(t *testing.T) {
	server := jsonrpc.NewServer(pool.New().WithMaxGoroutines(1), log.NewNopZapLogger())
	cases := map[string]struct {
		padding string
		message string
	}{
		"split four-byte runes": {
			padding: strings.Repeat("👍", 378),
			message: "unexpected '@', expected a value [line 1, position 427]",
		},
		"split four-byte runes in a shorter request": {
			padding: strings.Repeat("👍", 251),
			message: "unexpected '@', expected a value [line 1, position 300]",
		},
		"invalid UTF-8 in the discarded prefix": {
			padding: strings.Repeat("\xa3", 800),
			message: "unexpected '@', expected a value [line 1, position 849]",
		},
		"valid and invalid UTF-8 in the discarded prefix": {
			padding: strings.Repeat("é\xa3€\xa3👍", 160),
			message: "unexpected '@', expected a value [line 1, position 849]",
		},
		"sparse unicode among ASCII runs": {
			padding: strings.Repeat(strings.Repeat("a", 62)+"é", 20),
			message: "unexpected '@', expected a value [line 1, position 1309]",
		},
		"invalid UTF-8 among ASCII runs": {
			padding: strings.Repeat(strings.Repeat("a", 63)+"\xa3", 20),
			message: "unexpected '@', expected a value [line 1, position 1329]",
		},
	}
	for desc, test := range cases {
		t.Run(desc, func(t *testing.T) {
			for _, chunkSize := range []int{509, 510, 511} {
				t.Run(fmt.Sprintf("%d-byte reads", chunkSize), func(t *testing.T) {
					request := `{"jsonrpc":"2.0","method":"x","padding":"` + test.padding + `","id":@` + strings.Repeat("x", 96) + `}`
					reader := &maxChunkReader{Reader: strings.NewReader(request), size: chunkSize}
					res, httpHeader, err := server.HandleReader(t.Context(), reader)
					require.NoError(t, err)
					assert.NotNil(t, httpHeader)
					var response struct {
						Error struct {
							Code int
							Data string
						}
					}
					require.NoError(t, json.Unmarshal(res, &response))
					assert.Equal(t, jsonrpc.InvalidJSON, response.Error.Code)
					rows := strings.Split(response.Error.Data, "\n")
					require.Len(t, rows, 3)
					assert.Equal(t, test.message, rows[2])
					marker := strings.IndexByte(rows[1], '^')
					line := []rune(rows[0])
					require.GreaterOrEqual(t, marker, 0)
					require.Less(t, marker, len(line))
					assert.Equal(t, '@', line[marker], "caret must point at the offending token")
				})
			}
		})
	}
}
