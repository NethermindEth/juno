package eth

import (
	"encoding/hex"
	"errors"
	"fmt"
)

// DataBytes is a []byte that JSON-decodes from a 0x-prefixed hex string,
// matching the Ethereum JSON-RPC "data" wire format. An empty payload ("0x") is allowed.
// Unbounded — log/call data is capped by the L1 block gas limit (~3.75Mb at 30M max block gas)
type DataBytes []byte

func (h *DataBytes) UnmarshalJSON(input []byte) error {
	raw, err := unquoteHex(input)
	if err != nil {
		return err
	}
	if len(raw)%2 != 0 {
		return errors.New("odd length")
	}
	out := make([]byte, len(raw)/2)
	if _, err := hex.Decode(out, raw); err != nil {
		return fmt.Errorf("invalid hex: %w", err)
	}
	*h = out
	return nil
}

// Log represents a contract log event as juno consumes it. Only the
// fields actually read today are declared; other fields in an eth_getLogs
// response are silently dropped during unmarshal.
type Log struct {
	Address     Address   `json:"address"`
	Topics      []Hash    `json:"topics"`
	Data        DataBytes `json:"data"`
	BlockNumber HexU64    `json:"blockNumber"`
	Removed     bool      `json:"removed"`
}

// Receipt is the trimmed-down view of an Ethereum transaction receipt.
// Only Logs is read in juno. All other fields in the
// eth_getTransactionReceipt JSON response are ignored.
type Receipt struct {
	Logs []Log `json:"logs"`
}
