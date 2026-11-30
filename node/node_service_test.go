package node_test

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/NethermindEth/juno/blockchain/networks"
	"github.com/NethermindEth/juno/node"
	"github.com/NethermindEth/juno/utils/log"
	"github.com/sourcegraph/conc"
	"github.com/stretchr/testify/require"
)

// serviceFunc adapts a function to service.Service.
type serviceFunc func(ctx context.Context) error

func (f serviceFunc) Run(ctx context.Context) error { return f(ctx) }

func TestStartService(t *testing.T) {
	newNode := func(t *testing.T) *node.Node {
		t.Helper()
		n, err := node.New(&node.Config{
			DatabasePath:                       t.TempDir(),
			DBCompression:                      "zstd",
			Network:                            networks.Sepolia,
			DisableL1Verification:              true,
			SubmittedTransactionsCacheEntryTTL: time.Second,
		}, "v0.3", log.NewLevel(log.INFO))
		require.NoError(t, err)
		return n
	}

	t.Run("error stops the node", func(t *testing.T) {
		n := newNode(t)
		synctest.Test(t, func(t *testing.T) {
			wg := conc.NewWaitGroup()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			n.StartService(wg, ctx, cancel, serviceFunc(func(context.Context) error {
				return errors.New("boom")
			}))
			wg.Wait()

			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	})

	t.Run("panic stops the node and propagates", func(t *testing.T) {
		n := newNode(t)
		synctest.Test(t, func(t *testing.T) {
			wg := conc.NewWaitGroup()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			n.StartService(wg, ctx, cancel, serviceFunc(func(context.Context) error {
				panic("boom")
			}))

			require.Panics(t, wg.Wait)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	})

	t.Run("Goexit stops the node", func(t *testing.T) {
		n := newNode(t)
		synctest.Test(t, func(t *testing.T) {
			wg := conc.NewWaitGroup()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			n.StartService(wg, ctx, cancel, serviceFunc(func(context.Context) error {
				runtime.Goexit()
				return nil
			}))
			wg.Wait()

			require.ErrorIs(t, ctx.Err(), context.Canceled)
		})
	})

	t.Run("nil return stops only that service", func(t *testing.T) {
		n := newNode(t)
		synctest.Test(t, func(t *testing.T) {
			wg := conc.NewWaitGroup()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			// Runs for the node's lifetime.
			stopped := make(chan struct{})
			n.StartService(wg, ctx, cancel, serviceFunc(func(ctx context.Context) error {
				<-ctx.Done()
				close(stopped)
				return nil
			}))
			// Finishes its work right away.
			n.StartService(wg, ctx, cancel, serviceFunc(func(context.Context) error {
				return nil
			}))

			// Wait until the short-lived service has returned and the
			// long-running one is blocked on ctx (or has been stopped).
			synctest.Wait()

			require.NoError(t, ctx.Err())
			select {
			case <-stopped:
				t.Fatal("long-running service was stopped by another service's nil return")
			default:
			}

			// A real shutdown still stops the long-running service.
			cancel()
			wg.Wait()
			<-stopped
		})
	})
}
