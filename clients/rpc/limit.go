package rpc

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/gorilla/websocket"
)

// defaultMaxResponseSize caps one answer from the RPC sync node, counted after decompression.
// The largest real answer measured is 19.66 MB, 1.7 times below it: getBlockWithReceipts of
// mainnet block 1,256,131 (Starknet 0.13.3, 4,332 transactions). Other maxima: 7.69 MB for a
// sepolia block, 3.34 MB for a class, 3.32 MB for a CASM, 0.97 MB for a state update. Mainnet
// blocks were sampled by transaction, event and state-diff counts, not sized one by one. It is
// also go-ethereum's own websocket default.
const defaultMaxResponseSize = 32 << 20

// ErrResponseTooLarge is returned when an answer from the RPC sync node exceeds the size limit.
// Over websocket, every call waiting on the connection fails with it, since the connection is
// closed.
var ErrResponseTooLarge = errors.New("answer from the RPC sync node exceeds the size limit")

// limitedTransport stops reading an answer body past limit bytes. The transport has already
// decompressed the body, so the limit applies to the decoded size.
type limitedTransport struct {
	base  http.RoundTripper
	limit int64
}

func (t limitedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, t.limit)
	return resp, nil
}

// sizeLimitError replaces the transports' own errors for an oversized answer, which neither
// say what was too large nor name the limit.
func (c *Client) sizeLimitError(err error) error {
	var maxBytesErr *http.MaxBytesError
	if !errors.As(err, &maxBytesErr) && !errors.Is(err, websocket.ErrReadLimit) {
		return err
	}
	return fmt.Errorf("%w of %s", ErrResponseTooLarge, formatSize(c.sizeLimit))
}

func formatSize(bytes int64) string {
	const mib = 1 << 20
	if bytes%mib == 0 {
		return fmt.Sprintf("%d MiB", bytes/mib)
	}
	return fmt.Sprintf("%d bytes", bytes)
}
