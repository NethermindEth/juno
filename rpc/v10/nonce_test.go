package rpcv10_test

import (
	"testing"

	"github.com/NethermindEth/juno/rpc/devnet"
	"github.com/stretchr/testify/assert"
)

func TestNoncePreConfirmed(t *testing.T) {
	t.Parallel()
	fixture := devnet.NewPreConfirmedReadFixture(t, rpcVersion)
	read := func(blockID, want, stage string) {
		t.Helper()
		params := devnet.JSONParams(t, map[string]any{
			"block_id": blockID, "contract_address": fixture.Account.String(),
		})
		var nonce string
		fixture.MustCall(t, "starknet_getNonce", params, &nonce)
		assert.Equal(t, want, nonce, stage)
	}
	for _, update := range []struct{ name, nonce string }{
		{"first block", "0xc"}, {"delta", "0xd"}, {"replacement", "0xe"}, {"new tip", "0xf"},
	} {
		fixture.Advance(t)
		read("pre_confirmed", update.nonce, update.name)
		read("latest", "0xb", update.name)
	}
}
