package value

import (
	"errors"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/NethermindEth/juno/utils/cbor"
	"github.com/NethermindEth/juno/utils/cbor/fastcbor"
	"github.com/NethermindEth/juno/utils/log"
	"go.uber.org/zap"
)

// todo(danielntmd): Revisit the package-level helpers when typed buckets can supply a decoder
// to direct readers such as core/indexed.

// UnmarshalWithFallback tries fastcbor first and retries with fxamacker on a decode error.
// Trailing bytes produce an error without a retry.
func UnmarshalWithFallback[T any](data []byte, v *T) error {
	err := fastcbor.Unmarshal(data, v)
	if err == nil || errors.Is(err, fastcbor.ErrExtraneousData) {
		return err
	}
	warnFallback[T](err)
	return cbor.Unmarshal(data, v)
}

// UnmarshalFirstWithFallback reads one record with fastcbor, retrying with fxamacker on error.
// It returns the remaining bytes.
func UnmarshalFirstWithFallback[T any](data []byte, v *T) ([]byte, error) {
	rest, err := fastcbor.UnmarshalFirst(data, v)
	if err == nil {
		return rest, nil
	}
	warnFallback[T](err)
	return cbor.UnmarshalFirst(data, v)
}

var fallbackLogger atomic.Pointer[log.StructuredLogger]

// SetFallbackLogger sets the logger for sampled fallback warnings. Pass nil to disable logging.
// todo(danielntmd): It reports errors only, not a wrong value returned without one.
func SetFallbackLogger(l log.StructuredLogger) {
	if l == nil {
		fallbackLogger.Store(nil)
		return
	}

	const (
		interval   = time.Minute
		first      = 5
		thereafter = 100
	)
	l = log.Sampled(l, interval, first, thereafter)
	fallbackLogger.Store(&l)
}

func warnFallback[T any](err error) {
	if l := fallbackLogger.Load(); l != nil {
		(*l).Warn("cbor: fastcbor failed, decoding with fxamacker",
			zap.String("type", reflect.TypeFor[T]().String()), zap.Error(err))
	}
}
