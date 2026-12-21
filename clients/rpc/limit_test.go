package rpc_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/clients/rpc"
	"github.com/NethermindEth/juno/clients/rpc/testutils"
	"github.com/NethermindEth/juno/clients/timeout"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testLimit = 64 << 10
	// The largest real answer measured: getBlockWithReceipts of mainnet block 1,256,131, with
	// proof facts as the client asks for them.
	largestRealAnswer = 19_661_811
	// An endless answer stops here, so a client without a limit fails instead of filling memory.
	endlessBackstop = 64 << 20
)

// answer describes the remote's answer to one request: a JSON-RPC result string sized so
// the whole message is exactly size bytes, or a result string that never ends.
type answer struct {
	size    int
	endless bool
}

// sizedAnswer is the JSON-RPC answer to request id whose string result makes it size bytes long.
func sizedAnswer(id json.RawMessage, size int) []byte {
	head, tail := answerHead(id), []byte(`"}`)
	return slices.Concat(head, bytes.Repeat([]byte("x"), size-len(head)-len(tail)), tail)
}

func answerHead(id json.RawMessage) []byte {
	return slices.Concat([]byte(`{"jsonrpc":"2.0","id":`), id, []byte(`,"result":"`))
}

// writeEndless writes an answer whose result never ends until the client hangs up, and
// reports how many bytes it got out.
func writeEndless(w io.Writer, id json.RawMessage, written chan<- int) {
	total, chunk := 0, bytes.Repeat([]byte("x"), 32<<10)
	n, err := w.Write(answerHead(id))
	total += n
	for err == nil && total < endlessBackstop {
		n, err = w.Write(chunk)
		total += n
	}
	written <- total
}

func requestID(t *testing.T, body []byte) json.RawMessage {
	var request struct {
		ID json.RawMessage `json:"id"`
	}
	assert.NoError(t, json.Unmarshal(body, &request))
	return request.ID
}

// remote serves the n-th request with answers[n-1], repeating the last answer. Endless
// answers report the bytes they wrote on the returned channel.
type remote func(t *testing.T, answers ...answer) (*url.URL, <-chan int)

func httpRemote(t *testing.T, answers ...answer) (*url.URL, <-chan int) {
	written := make(chan int, 1)
	var requests atomic.Int64
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(t, err) {
			return
		}
		id := requestID(t, body)
		a := answers[min(int(requests.Add(1)), len(answers))-1]
		if a.endless {
			writeEndless(w, id, written)
			return
		}
		_, _ = w.Write(sizedAnswer(id, a.size))
	})
	return testutils.Listen(t, handler), written
}

func wsRemote(t *testing.T, answers ...answer) (*url.URL, <-chan int) {
	written := make(chan int, 1)
	var requests atomic.Int64
	upgrader := websocket.Upgrader{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			id := requestID(t, msg)
			a := answers[min(int(requests.Add(1)), len(answers))-1]
			if !a.endless {
				// One frame, so its header already says how large the message is.
				if conn.WriteMessage(websocket.TextMessage, sizedAnswer(id, a.size)) != nil {
					return
				}
				continue
			}
			// Many frames, so the client only finds out by reading.
			frames, err := conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			writeEndless(frames, id, written)
			return
		}
	})
	serverURL := testutils.Listen(t, handler)
	serverURL.Scheme = "ws"
	return serverURL, written
}

func newLimitedClient(t *testing.T, serverURL *url.URL, opts ...rpc.Option) *rpc.Client {
	t.Helper()
	// Generous, so that a missing limit shows as a wrong answer rather than a timeout.
	timeouts := timeout.New([]time.Duration{10 * time.Second}, true)
	opts = append([]rpc.Option{rpc.WithMaxRetries(0)}, opts...)
	client, err := rpc.New(t.Context(), serverURL, timeouts, log.NewNopZapLogger(), opts...)
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}

func requireTooLarge(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, rpc.ErrResponseTooLarge)
	assert.ErrorContains(t, err, "exceeds the size limit of 65536 bytes")
}

func TestResponseSizeLimit(t *testing.T) {
	transports := []struct {
		name   string
		remote remote
	}{
		{name: "http", remote: httpRemote},
		{name: "ws", remote: wsRemote},
	}

	for _, transport := range transports {
		t.Run(transport.name, func(t *testing.T) {
			t.Run("answer of exactly the limit is read", func(t *testing.T) {
				serverURL, _ := transport.remote(t, answer{size: testLimit})
				client := newLimitedClient(t, serverURL, rpc.WithMaxResponseSize(testLimit))

				got, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})

				require.NoError(t, err)
				assert.Greater(t, len(*got), testLimit-100)
				assert.Equal(t, strings.Repeat("x", len(*got)), *got)
			})

			t.Run("answer one byte over the limit is refused, the next one is read", func(t *testing.T) {
				serverURL, _ := transport.remote(t, answer{size: testLimit + 1}, answer{size: 100})
				client := newLimitedClient(t, serverURL, rpc.WithMaxResponseSize(testLimit))

				_, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})
				requireTooLarge(t, err)

				got, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})
				require.NoError(t, err)
				assert.NotEmpty(t, *got)
			})

			t.Run("endless answer is cut off at the limit", func(t *testing.T) {
				serverURL, written := transport.remote(t, answer{endless: true})
				client := newLimitedClient(t, serverURL, rpc.WithMaxResponseSize(testLimit))

				_, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})

				requireTooLarge(t, err)
				select {
				case n := <-written:
					// The client hung up: the remote could not write its whole answer.
					assert.Less(t, n, endlessBackstop)
				case <-time.After(10 * time.Second):
					t.Fatal("the remote kept writing after the client refused the answer")
				}
			})

			t.Run("largest real answer fits the default limit", func(t *testing.T) {
				serverURL, _ := transport.remote(t, answer{size: largestRealAnswer})
				client := newLimitedClient(t, serverURL)

				got, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})

				require.NoError(t, err)
				assert.Greater(t, len(*got), largestRealAnswer-100)
			})
		})
	}

	t.Run("http/gzip answer is limited by its decoded size", func(t *testing.T) {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			if !assert.NoError(t, err) {
				return
			}
			if !assert.Contains(t, r.Header.Get("Accept-Encoding"), "gzip") {
				return
			}
			w.Header().Set("Content-Encoding", "gzip")
			compressed := gzip.NewWriter(w)
			_, _ = compressed.Write(sizedAnswer(requestID(t, body), testLimit+1))
			_ = compressed.Close()
		})
		client := newLimitedClient(t, testutils.Listen(t, handler), rpc.WithMaxResponseSize(testLimit))

		_, err := client.Call(t.Context(), rpc.SpecVersion, rpc.NoParams{})

		requireTooLarge(t, err)
	})
}
