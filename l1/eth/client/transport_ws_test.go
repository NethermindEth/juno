package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NethermindEth/juno/l1/eth"
	"github.com/NethermindEth/juno/l1/eth/client"
	"github.com/NethermindEth/juno/l1/internal/clienttest"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestWS_UnaryCall(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		assert.Equal(t, "eth_chainId", req.Method)
		return "0x539", nil
	})

	cli := newTestClient(t, srv)

	raw, err := cli.Call(t.Context(), "eth_chainId")
	require.NoError(t, err)
	assert.Equal(t, `"0x539"`, string(raw))
}

func TestWS_ContextCancelMidCall(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	// Handler signals on arrival then blocks, so the caller cancels with the
	// call reliably in flight - no wall-clock guessing.
	received := make(chan struct{})
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		close(received)
		<-gate
		return "0x0", nil
	})

	cli := newTestClient(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-received
		cancel()
	}()
	_, err := cli.Call(ctx, "eth_chainId")
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "expected context.Canceled, got %v", err)
}

func TestWS_PingsServerPeriodically(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	newTestClient(t, srv, client.WithPingConfig(20*time.Millisecond, time.Second))

	require.Eventually(t, func() bool {
		return srv.PingsReceived() >= 3
	}, 2*time.Second, 10*time.Millisecond,
		"expected >= 3 pings within window; got %d", srv.PingsReceived())
}

func TestWS_UnansweredPingClosesConn(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(_ clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		return "0xfeed", nil
	})
	cli := newTestClient(t, srv, client.WithPingConfig(20*time.Millisecond, 50*time.Millisecond))

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)
	srv.SetDropPings(true)

	// The client, not just the server, must see the conn as dead.
	select {
	case err := <-sub.Err():
		require.ErrorIs(t, err, client.ErrTransportClosed)
		assert.Contains(t, err.Error(), "pinging ws")
	case <-time.After(2 * time.Second):
		t.Fatal("Err() did not fire after ping timeout")
	}
	require.Eventually(t, func() bool { return srv.WSConnCount() == 0 },
		2*time.Second, 10*time.Millisecond, "conn not closed after ping timeout")
}

func TestWS_MalformedFramesDoNotBreakClient(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(_ clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		return "0x1", nil
	})

	cli := newTestClient(t, srv)

	frames := [][]byte{
		// Unparseable top-level JSON.
		[]byte(`{not json`),
		// No id and an unknown method.
		[]byte(`{"jsonrpc":"2.0","method":"unknown_method"}`),
		// Response with a non-numeric id.
		[]byte(`{"jsonrpc":"2.0","id":"not-a-number","result":"0x1"}`),
		// Response with a numeric id that doesn't match any in-flight call.
		[]byte(`{"jsonrpc":"2.0","id":999999,"result":"0x1"}`),
		// Notification for an unknown subscription id.
		[]byte(`{"jsonrpc":"2.0","method":"eth_subscription",` +
			`"params":{"subscription":"0xdead","result":{}}}`),
		// Notification with broken envelope (decode fails on params).
		[]byte(`{"jsonrpc":"2.0","method":"eth_subscription","params":"oops"}`),
		// Truncated response.
		[]byte(`{"jsonrpc":"2.0","id":1,"result":`),
	}
	for _, f := range frames {
		require.NoError(t, srv.PushRawFrame(t.Context(), f),
			"server-side write should not fail")
	}

	raw, err := cli.Call(t.Context(), "eth_chainId")
	require.NoError(t, err, "transport must survive every malformed frame")
	assert.Equal(t, `"0x1"`, string(raw))
}

// TestWS_ConcurrentCallsGetTheirOwnReplies drives the id-routing table with
// parallel callers; a mis-keyed reply surfaces as a caller receiving another
// caller's block number.
func TestWS_ConcurrentCallsGetTheirOwnReplies(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		if req.Method != "eth_getBlockByNumber" {
			return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
		}
		// Echo the requested tag back as the block number, correlating
		// each reply with exactly one call.
		var tag string
		if err := json.Unmarshal(req.Params[0], &tag); err != nil {
			return nil, &clienttest.TestRPCError{Code: -32602, Message: err.Error()}
		}
		return tag, nil
	})

	cli := newTestClient(t, srv)

	const goroutines, callsEach = 8, 25
	var wg sync.WaitGroup
	errCh := make(chan error, goroutines*callsEach)
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range callsEach {
				tag := fmt.Sprintf("0x%x", uint64(g*callsEach+i+1))
				raw, err := cli.Call(t.Context(), "eth_getBlockByNumber", tag)
				if err != nil {
					errCh <- err
					return
				}
				if want := fmt.Sprintf("%q", tag); string(raw) != want {
					errCh <- fmt.Errorf("cross-wired reply: got %s, want %s", raw, want)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

// TestWS_CloseRacesInFlightCalls verifies no caller hangs or panics when the
// client closes with calls in flight: each returns client.ErrClosed.
func TestWS_CloseRacesInFlightCalls(t *testing.T) {
	received := make(chan struct{}, 1)
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(_ clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		select {
		case received <- struct{}{}:
		default:
		}
		<-gate
		return "0x1", nil
	})

	cli := newTestClient(t, srv)

	const callers = 16
	done := make(chan error, callers)
	for range callers {
		go func() {
			_, err := cli.Call(t.Context(), "eth_chainId")
			done <- err
		}()
	}

	<-received // at least one call is in the server's hands
	cli.Close()

	for range callers {
		select {
		case err := <-done:
			require.Error(t, err)
			require.ErrorIs(t, err, client.ErrClosed)
		case <-time.After(5 * time.Second):
			t.Fatal("caller hung after Close")
		}
	}
}

func TestWS_NewFailsWhenServerUnreachable(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	url := srv.WSURL()
	srv.Close()

	_, err := client.New(t.Context(), url, client.WithDialTimeout(time.Second))
	require.Error(t, err)
}

func TestWS_SubscribeReceivesLogs(t *testing.T) {
	const subID = "0x1a2b3c"
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			assert.GreaterOrEqual(t, len(req.Params), 1)
			return subID, nil
		case "eth_unsubscribe":
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 4)
	q := client.FilterQuery{Topics: [][]eth.Hash{{eth.HashFromString(
		"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b",
	)}}}
	sub, err := cli.SubscribeLogs(t.Context(), q, sink)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	for _, bnHex := range []string{"0x10", "0x11"} {
		require.NoError(t, srv.PushNotification(t.Context(), subID, map[string]any{
			"topics":      []string{"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b"},
			"data":        "0x",
			"blockNumber": bnHex,
			"removed":     false,
		}))
	}

	got := receiveLogs(t, sink, 2, 2*time.Second)
	require.Len(t, got, 2)
	assert.Equal(t, uint64(0x10), uint64(got[0].BlockNumber))
	assert.Equal(t, uint64(0x11), uint64(got[1].BlockNumber))

	select {
	case err, open := <-sub.Err():
		t.Fatalf("Err() fired unexpectedly: err=%v open=%v", err, open)
	default:
	}
}

func TestWS_SubscribeServerError(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		return nil, &clienttest.TestRPCError{Code: -32601, Message: "method not supported"}
	})
	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	_, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "subscribing to logs")
	assert.Contains(t, err.Error(), "method not supported")
}

func TestWS_ServerKillsConnection(t *testing.T) {
	const subID = "0xdeadbeef"
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		assert.Equal(t, "eth_subscribe", req.Method)
		return subID, nil
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)

	srv.KillWSConns()

	select {
	case err := <-sub.Err():
		assert.Error(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("Err() did not fire after server killed the connection")
	}
}

func TestWS_UnsubscribeIssuesCall(t *testing.T) {
	const subID = "0xabc"
	var sawUnsub atomic.Bool
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return subID, nil
		case "eth_unsubscribe":
			sawUnsub.Store(true)
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)

	sub.Unsubscribe()

	select {
	case _, open := <-sub.Err():
		assert.False(t, open, "Err() should be closed after Unsubscribe")
	case <-time.After(time.Second):
		t.Fatal("Err() did not close after Unsubscribe")
	}
	require.Eventually(t, sawUnsub.Load, 2*time.Second, 10*time.Millisecond,
		"server never received eth_unsubscribe")
}

func TestWS_ClientCloseFailsActiveSubscriptions(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		return "0xfeed", nil
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)

	cli.Close()

	select {
	case err := <-sub.Err():
		assert.ErrorIs(t, err, client.ErrTransportClosed)
	case <-time.After(2 * time.Second):
		t.Fatal("Err() did not fire after client.Close")
	}
}

func TestWS_SubscribeOmitsBlockRange(t *testing.T) {
	const subID = "0xfeed"
	type capturedSub struct {
		params []json.RawMessage
	}
	var captured atomic.Pointer[capturedSub]

	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		if req.Method == "eth_subscribe" {
			captured.Store(&capturedSub{params: req.Params})
			return subID, nil
		}
		if req.Method == "eth_unsubscribe" {
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	got := captured.Load()
	require.NotNil(t, got, "eth_subscribe was never received by the test server")
	require.Len(t, got.params, 2, `expected ["logs", <filter>] params`)

	var filter map[string]any
	require.NoError(t, json.Unmarshal(got.params[1], &filter))
	_, hasFrom := filter["fromBlock"]
	assert.False(
		t, hasFrom,
		`eth_subscribe filter must omit "fromBlock" for a live-logs subscription; got %v`,
		filter,
	)
	_, hasTo := filter["toBlock"]
	assert.False(
		t, hasTo,
		`eth_subscribe filter must omit "toBlock" for a live-logs subscription; got %v`,
		filter,
	)
}

func TestWS_SubscribeCtxCancelBeforeReplyReleasesServerSub(t *testing.T) {
	const subID = "0xabc"
	release := make(chan struct{})
	gotSubscribe := make(chan struct{}, 1)
	gotUnsubscribe := make(chan string, 1)

	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			gotSubscribe <- struct{}{}
			<-release // hold the reply until the test cancels the ctx
			return subID, nil
		case "eth_unsubscribe":
			var id string
			_ = json.Unmarshal(req.Params[0], &id)
			gotUnsubscribe <- id
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	sink := make(chan *eth.Log, 1)
	subErr := make(chan error, 1)
	go func() {
		_, e := cli.SubscribeLogs(ctx, client.FilterQuery{}, sink)
		subErr <- e
	}()

	// Cancel while the server holds the reply, forcing the caller onto ctx.Done().
	<-gotSubscribe
	cancel()
	require.ErrorIs(t, <-subErr, context.Canceled)

	// Releasing the abandoned reply must trigger the unsubscribe.
	close(release)
	select {
	case id := <-gotUnsubscribe:
		require.Equal(t, subID, id)
	case <-time.After(2 * time.Second):
		t.Fatal("transport did not release the orphaned server-side subscription")
	}
}

func TestWS_UnsubscribeToleratesServerRejection(t *testing.T) {
	const subID = "0xrej"
	var unsubAttempted atomic.Bool

	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return subID, nil
		case "eth_unsubscribe":
			unsubAttempted.Store(true)
			return nil, &clienttest.TestRPCError{Code: -32000, Message: "subscription not found"}
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)

	sub.Unsubscribe()
	require.True(t, unsubAttempted.Load(), "Unsubscribe must attempt eth_unsubscribe")
}

func TestWS_SubscribeDispatchDecodeFailure(t *testing.T) {
	const subID = "0xc0de"
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return subID, nil
		case "eth_unsubscribe":
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log, 1)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)
	defer sub.Unsubscribe()

	// topics expects an array of hex strings; a string forces the unmarshal to fail.
	require.NoError(t, srv.PushNotification(t.Context(), subID, map[string]any{
		"topics": "not-an-array",
	}))

	select {
	case errOut, open := <-sub.Err():
		assert.True(t, open, "Err() must deliver the cause before closing")
		require.Error(t, errOut)
		assert.Contains(t, errOut.Error(), "decoding log")
	case <-time.After(2 * time.Second):
		t.Fatal("Err() did not fire on undecodable notification payload")
	}
}

func TestWS_SubscribeReturnsCtxErrAfterCancellation(t *testing.T) {
	received := make(chan struct{})
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(_ clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		close(received)
		<-gate
		return "0xfeed", nil
	})

	cli := newTestClient(t, srv)

	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		<-received
		cancel()
	}()
	sink := make(chan *eth.Log, 1)
	_, err := cli.SubscribeLogs(ctx, client.FilterQuery{}, sink)
	require.Error(t, err)
	assert.True(t, errors.Is(err, context.Canceled), "expected ctx.Canceled, got %v", err)
}

func TestWS_SlowSubscriberFailsInsteadOfStallingConn(t *testing.T) {
	const subID = "0x5109"
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return subID, nil
		case "eth_unsubscribe":
			return true, nil
		case "eth_chainId":
			return "0x1", nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	sink := make(chan *eth.Log)
	sub, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)

	// 2x the internal buffer guarantees overflow.
	for range 128 {
		require.NoError(t, srv.PushNotification(t.Context(), subID, map[string]any{
			"topics":      []string{"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b"},
			"data":        "0x",
			"blockNumber": "0x10",
			"removed":     false,
		}))
	}

	select {
	case err := <-sub.Err():
		require.ErrorIs(t, err, client.ErrSubscriptionQueueOverflow)
	case <-time.After(2 * time.Second):
		t.Fatal("subscription Err() did not fire on queue overflow")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	raw, err := cli.Call(ctx, "eth_chainId")
	require.NoError(t, err, "unary call stalled by a slow subscriber")
	assert.Equal(t, `"0x1"`, string(raw))
}

// TestWS_DuplicateSubscriptionIDFailsPreviousOwner: a server that hands out
// the same id twice routes it to the newer subscription only, so the older one
// must fail, and its Unsubscribe must not tear down the newer one.
func TestWS_DuplicateSubscriptionIDFailsPreviousOwner(t *testing.T) {
	const subID = "0xd0d0"
	var unsubCalls atomic.Int32
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return subID, nil
		case "eth_unsubscribe":
			unsubCalls.Add(1)
			return true, nil
		case "eth_chainId":
			return "0x1", nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	firstSink := make(chan *eth.Log, 1)
	first, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, firstSink)
	require.NoError(t, err)
	secondSink := make(chan *eth.Log, 1)
	second, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, secondSink)
	require.NoError(t, err)
	defer second.Unsubscribe()

	select {
	case err := <-first.Err():
		require.ErrorIs(t, err, client.ErrDuplicateSubscriptionID)
	case <-time.After(2 * time.Second):
		t.Fatal("first subscription's Err() did not fire on a reused id")
	}

	first.Unsubscribe()
	// A unary round trip orders any eth_unsubscribe the client sent before it.
	_, err = cli.ChainID(t.Context())
	require.NoError(t, err)
	assert.Zero(t, unsubCalls.Load(), "eth_unsubscribe would cancel the second subscription")

	require.NoError(t, srv.PushNotification(t.Context(), subID, map[string]any{
		"topics":      []string{"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b"},
		"data":        "0x",
		"blockNumber": "0x10",
		"removed":     false,
	}))
	got := receiveLogs(t, secondSink, 1, 2*time.Second)
	require.Len(t, got, 1)
	assert.Equal(t, uint64(0x10), uint64(got[0].BlockNumber))
	assert.Empty(t, firstSink)

	select {
	case err, open := <-second.Err():
		t.Fatalf("second subscription's Err() fired: err=%v open=%v", err, open)
	default:
	}
}

// TestWS_DroppedNotificationsAreLoggedAtDebug: notifications the client
// cannot route or decode must be visible without trace logging.
func TestWS_DroppedNotificationsAreLoggedAtDebug(t *testing.T) {
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(_ clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		return "0x1", nil
	})
	obsCore, logs := observer.New(zapcore.DebugLevel)
	cli := newTestClient(t, srv, client.WithLogger(log.NewZapLoggerWithCore(obsCore)))

	frames := [][]byte{
		[]byte(`{"jsonrpc":"2.0","method":"eth_subscription",` +
			`"params":{"subscription":"0xdead","result":{}}}`),
		[]byte(`{"jsonrpc":"2.0","method":"eth_subscription","params":"oops"}`),
	}
	for _, f := range frames {
		require.NoError(t, srv.PushRawFrame(t.Context(), f))
	}
	// The read loop handles frames in order, so the reply follows the drops.
	_, err := cli.ChainID(t.Context())
	require.NoError(t, err)

	for _, msg := range []string{
		"drop notification for unknown subscription",
		"drop notification (decode failed)",
	} {
		entries := logs.FilterMessage(msg).All()
		require.Len(t, entries, 1, msg)
		assert.Equal(t, zapcore.DebugLevel, entries[0].Level, msg)
	}
}

// TestWS_SubscriptionErrorNotificationFailsSub: a provider that ends a
// subscription announces it as a notification carrying an error (and an id,
// which must not route it as a response). The cause must reach Err(), and the
// connection must stay usable for a new subscription.
func TestWS_SubscriptionErrorNotificationFailsSub(t *testing.T) {
	var subscribes, unsubCalls atomic.Int32
	srv := clienttest.NewTestServer(t)
	srv.SetHandler(func(req clienttest.TestRequest) (any, *clienttest.TestRPCError) {
		switch req.Method {
		case "eth_subscribe":
			return fmt.Sprintf("0x%x", 0xa0+subscribes.Add(1)), nil
		case "eth_unsubscribe":
			unsubCalls.Add(1)
			return true, nil
		}
		return nil, &clienttest.TestRPCError{Code: -32601, Message: req.Method}
	})

	cli := newTestClient(t, srv)

	first, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, make(chan *eth.Log, 1))
	require.NoError(t, err)

	// Verbatim shape seen from publicnode.
	frame := `{"jsonrpc":"2.0","method":"eth_subscription",` +
		`"params":{"error":{"code":-32000,"message":"Subscription timed out"},` +
		`"subscription":"0xa1"},"id":1}`
	require.NoError(t, srv.PushRawFrame(t.Context(), []byte(frame)))

	select {
	case err := <-first.Err():
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Subscription timed out")
		assert.Contains(t, err.Error(), "-32000")
	case <-time.After(2 * time.Second):
		t.Fatal("Err() did not fire on a subscription error notification")
	}
	first.Unsubscribe()

	sink := make(chan *eth.Log, 1)
	second, err := cli.SubscribeLogs(t.Context(), client.FilterQuery{}, sink)
	require.NoError(t, err)
	defer second.Unsubscribe()
	require.NoError(t, srv.PushNotification(t.Context(), "0xa2", map[string]any{
		"topics":      []string{"0xdb80dd488acf86d17c747445b0eabb5d57c541d3bd7b6b87af987858e5066b2b"},
		"data":        "0x",
		"blockNumber": "0x10",
		"removed":     false,
	}))
	got := receiveLogs(t, sink, 1, 2*time.Second)
	require.Len(t, got, 1)
	assert.Equal(t, 1, srv.WSConnCount(), "the connection must survive the error notification")
	assert.Zero(t, unsubCalls.Load(), "the server already dropped the failed subscription")
}
