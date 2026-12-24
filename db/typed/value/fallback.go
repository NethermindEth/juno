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

// UnmarshalWithFallback reads one record using the configured decoder and rejects trailing bytes.
func UnmarshalWithFallback[T any](data []byte, v *T) error {
	logger := fallbackLogger.Load()
	if logger == nil {
		return cbor.Unmarshal(data, v)
	}
	err := fastcbor.Unmarshal(data, v)
	if err == nil || errors.Is(err, fastcbor.ErrExtraneousData) {
		return err
	}
	warnFallback[T](*logger, err)
	return cbor.Unmarshal(data, v)
}

// UnmarshalFirstWithFallback reads the first record using the configured decoder and returns the
// remaining bytes.
func UnmarshalFirstWithFallback[T any](data []byte, v *T) ([]byte, error) {
	logger := fallbackLogger.Load()
	if logger == nil {
		return cbor.UnmarshalFirst(data, v)
	}
	rest, err := fastcbor.UnmarshalFirst(data, v)
	if err == nil {
		return rest, nil
	}
	warnFallback[T](*logger, err)
	return cbor.UnmarshalFirst(data, v)
}

var fallbackLogger atomic.Pointer[log.StructuredLogger]

// ConfigureFastReads sets the process-wide decoder mode at startup. When disabled,
// UnmarshalWithFallback and UnmarshalFirstWithFallback use fxamacker directly. When enabled,
// the supplied logger reports sampled fallbacks.
// todo(danielntmd): It reports errors only, not a wrong value returned without one.
func ConfigureFastReads(enabled bool, l log.StructuredLogger) {
	if !enabled {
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

func warnFallback[T any](l log.StructuredLogger, err error) {
	if l != nil {
		l.Warn("cbor: fastcbor failed, decoding with fxamacker",
			zap.String("type", reflect.TypeFor[T]().String()), zap.Error(err))
	}
}
