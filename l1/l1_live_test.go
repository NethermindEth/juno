package l1_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NethermindEth/juno/blockchain"
	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/core"
	"github.com/NethermindEth/juno/core/felt"
	statetestutils "github.com/NethermindEth/juno/core/state/testutils"
	"github.com/NethermindEth/juno/db/memory"
	"github.com/NethermindEth/juno/l1"
	"github.com/NethermindEth/juno/mocks"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// liveSub is a subscription the test fails on demand. Unlike fakeSubscription
// it is safe to fail from the test goroutine while Run unsubscribes.
type liveSub struct {
	errCh chan error
	once  sync.Once
}

func newLiveSub() *liveSub { return &liveSub{errCh: make(chan error, 1)} }

func (s *liveSub) Err() <-chan error { return s.errCh }

func (s *liveSub) Unsubscribe() { s.once.Do(func() { close(s.errCh) }) }

func (s *liveSub) fail(err error) {
	s.once.Do(func() {
		s.errCh <- err
		close(s.errCh)
	})
}

type watchCall struct {
	at   time.Time
	sink chan<- *l1.StateUpdate
}

// expectWatch makes each WatchStateUpdate call return the next sub in order
// and reports the call on the returned channel.
func expectWatch(provider *mocks.MockL1StateProvider, subs ...*liveSub) <-chan watchCall {
	calls := make(chan watchCall, len(subs))
	var prev *gomock.Call
	for _, sub := range subs {
		call := provider.
			EXPECT().
			WatchStateUpdate(gomock.Any(), gomock.Any()).
			DoAndReturn(func(_ context.Context, sink chan<- *l1.StateUpdate) (l1.Subscription, error) {
				calls <- watchCall{at: time.Now(), sink: sink}
				return sub, nil
			}).
			Times(1)
		if prev != nil {
			call.After(prev)
		}
		prev = call
	}
	return calls
}

func newLiveFixture(t *testing.T) (*blockchain.Blockchain, *mocks.MockL1StateProvider) {
	t.Helper()
	network := networks.Mainnet
	chain := blockchain.New(
		memory.New(),
		&network,
		blockchain.WithNewState(statetestutils.UseNewState()),
	)
	provider := mocks.NewMockL1StateProvider(gomock.NewController(t))
	provider.EXPECT().ChainID(gomock.Any()).Return(network.L1ChainID, nil).Times(1)
	provider.EXPECT().Close().Times(1)
	return chain, provider
}

// runClient starts Run and returns a func that stops it and checks its result.
func runClient(t *testing.T, client *l1.Client) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	return func() {
		cancel()
		require.NoError(t, <-done)
	}
}

func stateUpdate(l1Block, l2Block uint64) *l1.StateUpdate {
	return (&logStateUpdate{l1BlockNumber: l1Block, l2BlockNumber: l2Block}).ToStateUpdate()
}

func l1HeadAt(l2Block uint64) core.L1Head {
	return core.L1Head{
		BlockNumber: l2Block,
		BlockHash:   felt.NewFromUint64[felt.Felt](l2Block),
		StateRoot:   felt.NewFromUint64[felt.StateRootHash](l2Block),
	}
}

// TestUnansweredSubscribeIsRetried: a provider that never answers the first
// eth_subscribe must not stall the loop; the call times out, is retried, and
// the loop goes on polling the finalised height.
func TestUnansweredSubscribeIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		provider.EXPECT().LatestHeight(gomock.Any()).Return(uint64(0), nil).AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, nil).
			AnyTimes()
		var finalisedCalls atomic.Int32
		provider.
			EXPECT().
			FinalisedHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) {
				finalisedCalls.Add(1)
				return 0, nil
			}).
			AnyTimes()

		hung := provider.
			EXPECT().
			WatchStateUpdate(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, _ chan<- *l1.StateUpdate) (l1.Subscription, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}).
			Times(1)
		provider.
			EXPECT().
			WatchStateUpdate(gomock.Any(), gomock.Any()).
			Return(newLiveSub(), nil).
			Times(1).
			After(hung)

		client := l1.NewClient(
			provider, chain, log.NewNopZapLogger(),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Minute),
		)
		stop := runClient(t, client)

		time.Sleep(time.Hour)
		synctest.Wait()
		// One call from catch-up, then roughly one per minute once subscribed.
		assert.Greater(t, finalisedCalls.Load(), int32(50))

		stop()
	})
}

// TestFailingFinalisedHeightDoesNotStallReceiveLoop: while "finalized" fails
// for hours, a subscription error must still trigger a resubscribe (logged
// once it succeeds) and the new subscription's events must still be consumed.
func TestFailingFinalisedHeightDoesNotStallReceiveLoop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		start := time.Now()
		const outage = 6 * time.Hour

		provider.EXPECT().LatestHeight(gomock.Any()).Return(uint64(100), nil).AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), gomock.Any(), gomock.Any()).
			Return(nil, nil).
			AnyTimes()
		provider.
			EXPECT().
			FinalisedHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) {
				if time.Since(start) < outage {
					return 0, errors.New("finalized unavailable")
				}
				return 100, nil
			}).
			AnyTimes()

		first, second := newLiveSub(), newLiveSub()
		watchCalls := expectWatch(provider, first, second)

		obsCore, logs := observer.New(zapcore.InfoLevel)
		client := l1.NewClient(
			provider, chain, log.NewZapLoggerWithCore(obsCore),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Minute),
		)
		stop := runClient(t, client)
		<-watchCalls

		time.Sleep(time.Hour)
		first.fail(errors.New("subscription dropped"))

		resubscribe := <-watchCalls
		assert.Less(t, resubscribe.at.Sub(start), time.Hour+time.Minute,
			"resubscribe waited for the finalised height to recover")
		resubscribe.sink <- stateUpdate(50, 7)

		// The event was consumed during the outage, so the first successful
		// poll after it commits the head.
		time.Sleep(time.Until(start.Add(outage + 2*time.Minute)))
		synctest.Wait()
		got, err := chain.L1Head()
		require.NoError(t, err)
		assert.Equal(t, l1HeadAt(7), got)

		stop()
		assert.Equal(t, 1, logs.FilterMessage("Resubscribed to L1 updates").Len())
	})
}

// TestEventMissedDuringResubscribeIsApplied: an event mined while the
// subscription was down is fetched by the scan that follows the resubscribe,
// before the next poll tick.
func TestEventMissedDuringResubscribeIsApplied(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		start := time.Now()
		var latest, finalised atomic.Uint64
		latest.Store(100)
		finalised.Store(90)

		provider.
			EXPECT().
			LatestHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return latest.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FinalisedHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return finalised.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(0), uint64(100)).
			Return(nil, nil).
			Times(1)
		var gapScannedAt atomic.Int64
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(101), uint64(110)).
			DoAndReturn(func(context.Context, uint64, uint64) ([]*l1.StateUpdate, error) {
				gapScannedAt.Store(int64(time.Since(start)))
				return []*l1.StateUpdate{stateUpdate(105, 7)}, nil
			}).
			Times(1)

		first, second := newLiveSub(), newLiveSub()
		watchCalls := expectWatch(provider, first, second)

		client := l1.NewClient(
			provider, chain, log.NewNopZapLogger(),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Hour),
		)
		stop := runClient(t, client)
		<-watchCalls

		time.Sleep(10 * time.Minute)
		// Block 105 is mined while the subscription is down.
		latest.Store(110)
		first.fail(errors.New("subscription dropped"))
		<-watchCalls

		synctest.Wait()
		require.NotZero(t, gapScannedAt.Load(), "gap was not scanned after resubscribe")
		assert.Less(t, time.Duration(gapScannedAt.Load()), time.Hour,
			"gap was scanned by the poll tick, not the resubscribe")

		finalised.Store(110)
		time.Sleep(time.Hour)
		synctest.Wait()
		got, err := chain.L1Head()
		require.NoError(t, err)
		assert.Equal(t, l1HeadAt(7), got)

		stop()
	})
}

// TestSilentSubscriptionIsRepairedByPeriodicScan: a subscription that stops
// delivering without reporting an error is covered by the scan on each tick.
func TestSilentSubscriptionIsRepairedByPeriodicScan(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		var latest, finalised atomic.Uint64
		latest.Store(100)
		finalised.Store(90)

		provider.
			EXPECT().
			LatestHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return latest.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FinalisedHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return finalised.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(0), uint64(100)).
			Return(nil, nil).
			Times(1)
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(101), uint64(105)).
			Return([]*l1.StateUpdate{stateUpdate(103, 7)}, nil).
			Times(1)

		watchCalls := expectWatch(provider, newLiveSub())

		client := l1.NewClient(
			provider, chain, log.NewNopZapLogger(),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Minute),
		)
		stop := runClient(t, client)
		<-watchCalls

		time.Sleep(5 * time.Minute)
		latest.Store(105)
		time.Sleep(5 * time.Minute)
		finalised.Store(105)
		time.Sleep(5 * time.Minute)
		synctest.Wait()

		got, err := chain.L1Head()
		require.NoError(t, err)
		assert.Equal(t, l1HeadAt(7), got)

		stop()
	})
}

// TestReconciliationErrorIsRetried: a rejected scan range (as load-balanced
// providers do for a range ending at "latest") neither stops the loop nor
// advances the scan, so the next tick retries the same range.
func TestReconciliationErrorIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		var latest atomic.Uint64
		latest.Store(100)

		provider.
			EXPECT().
			LatestHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return latest.Load(), nil }).
			AnyTimes()
		provider.EXPECT().FinalisedHeight(gomock.Any()).Return(uint64(200), nil).AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(0), uint64(100)).
			Return(nil, nil).
			Times(1)
		rejected := provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(101), uint64(120)).
			Return(nil, errors.New("block range extends beyond current head")).
			Times(1)
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(101), uint64(120)).
			Return([]*l1.StateUpdate{stateUpdate(110, 9)}, nil).
			Times(1).
			After(rejected)

		first, second := newLiveSub(), newLiveSub()
		watchCalls := expectWatch(provider, first, second)

		client := l1.NewClient(
			provider, chain, log.NewNopZapLogger(),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Minute),
		)
		stop := runClient(t, client)
		<-watchCalls

		time.Sleep(30 * time.Second)
		latest.Store(120)
		// First tick at 1m is rejected, the second at 2m succeeds.
		time.Sleep(2 * time.Minute)
		synctest.Wait()

		got, err := chain.L1Head()
		require.NoError(t, err)
		assert.Equal(t, l1HeadAt(9), got)

		// The loop is still alive: a subscription error is still handled.
		first.fail(errors.New("subscription dropped"))
		<-watchCalls

		stop()
	})
}

// TestL1HeadDoesNotMoveBackwards: a scan that returns an event older than the
// committed head, or the event the subscription already delivered, leaves the
// head where it is.
func TestL1HeadDoesNotMoveBackwards(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chain, provider := newLiveFixture(t)
		var latest, finalised atomic.Uint64
		latest.Store(100)
		finalised.Store(100)

		provider.
			EXPECT().
			LatestHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return latest.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FinalisedHeight(gomock.Any()).
			DoAndReturn(func(context.Context) (uint64, error) { return finalised.Load(), nil }).
			AnyTimes()
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(0), uint64(100)).
			Return(nil, nil).
			Times(1)
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(101), uint64(104)).
			Return([]*l1.StateUpdate{stateUpdate(103, 40)}, nil).
			Times(1)
		provider.
			EXPECT().
			FilterStateUpdate(gomock.Any(), uint64(105), uint64(110)).
			Return([]*l1.StateUpdate{stateUpdate(105, 50)}, nil).
			Times(1)

		watchCalls := expectWatch(provider, newLiveSub())

		var heads []uint64
		client := l1.NewClient(
			provider, chain, log.NewNopZapLogger(),
			l1.WithResubscribeDelay(10*time.Second),
			l1.WithPollFinalisedInterval(time.Minute),
			l1.WithEventListener(l1.SelectiveListener{
				OnNewL1HeadCb: func(head *core.L1Head) { heads = append(heads, head.BlockNumber) },
			}),
		)
		stop := runClient(t, client)
		watch := <-watchCalls

		// The subscription delivers block 105 while the scan's view of
		// latest still lags at 100; the next tick commits it.
		watch.sink <- stateUpdate(105, 50)
		finalised.Store(105)
		time.Sleep(90 * time.Second)

		// The scan, still lagging, returns only the older block 103.
		latest.Store(104)
		finalised.Store(110)
		time.Sleep(time.Minute)

		// Then it reaches block 105, which the subscription already delivered.
		latest.Store(110)
		time.Sleep(time.Minute)
		synctest.Wait()

		got, err := chain.L1Head()
		require.NoError(t, err)
		assert.Equal(t, l1HeadAt(50), got)

		stop()
		assert.Equal(t, []uint64{50}, heads)
	})
}
