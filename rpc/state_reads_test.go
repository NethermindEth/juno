package rpc_test

import (
	"encoding/json"
	"fmt"
	"strconv"
	"testing"

	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHistoricalStateReads(t *testing.T) {
	t.Parallel()

	// Sepolia fixture state updates 0, 3 and 4 provide the expected values.
	const (
		account        = "0x43abaa073c768ebf039c0c4f46db9acc39e9ec165690418060a652aab39e7d8"
		deployedAt3    = "0x23be95f90bf41685e18a4356e57b0cfdc1da22bf382ead8b64108353915c1e5"
		classHash      = "0x1b661756bf7d16210fc611626e1af4569baa1781ffc964bd018f4585ae241c1"
		storageAddress = "0x49d36570d4e46f48e99674bd3fcc84644ddd6b96f7c741b1562b82f9e004dc7"
		storageKey     = "0x5d2e9527cbeb1a51aa084b0de7501f343b7b1bf24a0c427d6204a7b7988970"
		blockNotFound  = `{"code":24,"message":"Block not found"}`
		contractAbsent = `{"code":20,"message":"Contract not found"}`
		latest         = `"latest"`
		l1Accepted     = `"l1_accepted"`
	)
	reads := []struct {
		method, address, key string
		atBlock3, atHead     string
	}{
		{method: "starknet_getNonce", address: account, atBlock3: "0x7", atHead: "0xb"},
		{method: "starknet_getClassHashAt", address: deployedAt3, atBlock3: classHash, atHead: classHash},
		{
			method: "starknet_getStorageAt", address: storageAddress, key: storageKey,
			atBlock3: "0x0", atHead: deployedAt3,
		},
	}

	for _, version := range []devnet.Version{devnet.Version0_9, devnet.Version0_10} {
		t.Run(string(version), func(t *testing.T) {
			t.Parallel()
			node := devnet.NewSepolia(t, version, 5)
			empty := devnet.NewSepolia(t, version, 0)
			block3, err := node.Chain.BlockHeaderByNumber(3)
			require.NoError(t, err)
			hashID := fmt.Sprintf(`{"block_hash":%q}`, block3.Hash.String())

			assertError := func(t *testing.T, r devnet.Response, want string) {
				t.Helper()
				require.Empty(t, r.Result)
				assert.JSONEq(t, want, string(r.Error))
			}

			for _, read := range reads {
				t.Run(read.method, func(t *testing.T) {
					call := func(t *testing.T, n *devnet.Node, blockID, address, key string) devnet.Response {
						t.Helper()
						params, err := json.Marshal(struct {
							BlockID json.RawMessage `json:"block_id"`
							Address string          `json:"contract_address"`
							Key     string          `json:"key,omitempty"`
						}{BlockID: json.RawMessage(blockID), Address: address, Key: key})
						require.NoError(t, err)
						return n.Call(t, read.method, string(params))
					}
					assertValue := func(t *testing.T, blockID, want string) {
						t.Helper()
						got := call(t, node, blockID, read.address, read.key)
						require.Empty(t, got.Error)
						assert.JSONEq(t, strconv.Quote(want), string(got.Result))
					}

					for _, block := range []struct{ name, id, want string }{
						{"latest", latest, read.atHead},
						{"historical number", `{"block_number":3}`, read.atBlock3},
						{"historical hash", hashID, read.atBlock3},
					} {
						t.Run(block.name, func(t *testing.T) { assertValue(t, block.id, block.want) })
					}

					t.Run("L1 accepted", func(t *testing.T) {
						head := core.L1Head{
							BlockNumber: block3.Number,
							BlockHash:   block3.Hash,
							StateRoot:   block3.GlobalStateRoot,
						}
						require.NoError(t, node.Chain.SetL1Head(&head))
						assertValue(t, l1Accepted, read.atBlock3)

						// An L1 head ahead of the imported chain is capped at the local height.
						head.BlockNumber += 2
						require.NoError(t, node.Chain.SetL1Head(&head))
						assertValue(t, l1Accepted, read.atHead)
					})

					t.Run("empty chain", func(t *testing.T) {
						assertError(t, call(t, empty, latest, read.address, read.key), blockNotFound)
					})
					for _, blockID := range []string{`{"block_hash":"0xdead"}`, `{"block_number":99}`} {
						t.Run("missing block "+blockID, func(t *testing.T) {
							assertError(t, call(t, node, blockID, read.address, read.key), blockNotFound)
						})
					}
					t.Run("missing contract", func(t *testing.T) {
						assertError(t, call(t, node, latest, "0xdead", read.key), contractAbsent)
					})

					switch read.method {
					case "starknet_getClassHashAt", "starknet_getNonce":
						t.Run("system contracts", func(t *testing.T) {
							for _, address := range []string{"0x1", "0x2"} {
								assertError(t, call(t, node, latest, address, ""), contractAbsent)
							}
						})
						t.Run("before deployment", func(t *testing.T) {
							block2, err := node.Chain.BlockHeaderByNumber(2)
							require.NoError(t, err)
							require.NoError(t, node.Chain.SetL1Head(&core.L1Head{
								BlockNumber: block2.Number, BlockHash: block2.Hash, StateRoot: block2.GlobalStateRoot,
							}))
							hashID := fmt.Sprintf(`{"block_hash":%q}`, block2.Hash.String())
							for _, blockID := range []string{`{"block_number":2}`, hashID, l1Accepted} {
								assertError(t, call(t, node, blockID, deployedAt3, ""), contractAbsent)
							}
						})
					case "starknet_getStorageAt":
						t.Run("unset key", func(t *testing.T) {
							got := call(t, node, latest, read.address, "0x0")
							require.Empty(t, got.Error)
							assert.JSONEq(t, `"0x0"`, string(got.Result))
						})
					}
				})
			}
		})
	}
}
