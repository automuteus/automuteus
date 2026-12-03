package bot

import (
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/automuteus/automuteus/v8/internal/server"
	"github.com/automuteus/automuteus/v8/pkg/lock"
	"github.com/bsm/redislock"
)

// LockMetrics receives observations about the Redis locks the store hands out: how long each took to obtain, how
// long it was held, and whether it outlived its TTL. op is the function that asked for the lock.
type LockMetrics interface {
	RecordLockAttempt(kind server.LockKind, op string, result server.LockResult, wait time.Duration)
	RecordLockReleased(kind server.LockKind, op string, held time.Duration, expired bool)
}

var _ LockMetrics = (*server.Metrics)(nil)

// trackedLock wraps a redis lock to record how long it was held, and to log when it is released after its TTL
// already expired. An expired lock means another holder may have read state mid-update and overwritten it, so these
// show which locks have TTLs that are too short for the work done under them.
type trackedLock struct {
	l        *redislock.Lock
	key      string
	ttl      time.Duration
	obtained time.Time
	kind     server.LockKind
	op       string
	metrics  LockMetrics // nil records nothing
	// some callers release twice (a deferred Release plus SetDiscordGameState); the second release would otherwise
	// report ErrLockNotHeld and look like an expiry
	released atomic.Bool
}

func (t *trackedLock) Release(ctx context.Context) error {
	if t.released.Swap(true) {
		return nil
	}
	err := t.l.Release(ctx)
	held := time.Since(t.obtained)
	expired := errors.Is(err, redislock.ErrLockNotHeld)
	if expired {
		slog.Warn("lock expired before release",
			"key", t.key,
			"kind", string(t.kind),
			"op", t.op,
			"ttl_ms", t.ttl.Milliseconds(),
			"held_ms", held.Milliseconds())
	}
	if t.metrics != nil {
		t.metrics.RecordLockReleased(t.kind, t.op, held, expired)
	}
	return err
}

// obtainLock takes the lock at key and wraps it for tracking. It returns redislock's own errors, so callers keep
// deciding what a contended lock or an unreachable Redis means for them.
func (redisInterface *RedisInterface) obtainLock(kind server.LockKind, key string, ttl time.Duration, opts *redislock.Options) (lock.Lock, error) {
	op := lockCaller()
	start := time.Now()
	l, err := redislock.New(redisInterface.client).Obtain(ctx, key, ttl, opts)
	if err != nil {
		if redisInterface.locks != nil {
			result := server.LockError
			if errors.Is(err, redislock.ErrNotObtained) {
				result = server.LockContended
			}
			redisInterface.locks.RecordLockAttempt(kind, op, result, time.Since(start))
		}
		return nil, err
	}
	obtained := time.Now()
	if redisInterface.locks != nil {
		redisInterface.locks.RecordLockAttempt(kind, op, server.LockObtained, obtained.Sub(start))
	}
	return &trackedLock{l: l, key: key, ttl: ttl, obtained: obtained, kind: kind, op: op, metrics: redisInterface.locks}, nil
}

// lockCaller names the function that asked the store for a lock: the nearest caller that is not one of the store's
// own methods. It is the op label on lock metrics, so the set of values is bounded by the code.
func lockCaller() string {
	var pcs [12]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if frame.Function != "" && !strings.Contains(frame.Function, "RedisInterface") {
			return shortFuncName(frame.Function)
		}
		if !more {
			return "unknown"
		}
	}
}

// shortFuncName reduces a runtime function name such as "github.com/x/y/bot.(*Bot).processPlayer.func1" to
// "processPlayer": no package, receiver, or closure suffix.
func shortFuncName(full string) string {
	name := full[strings.LastIndex(full, "/")+1:]
	parts := strings.Split(name, ".")[1:] // drop the package
	for len(parts) > 1 && isClosureSuffix(parts[len(parts)-1]) {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return parts[len(parts)-1]
}

// isClosureSuffix reports whether part is a compiler-generated name: "func1", "gowrap2", "deferwrap1", or the bare
// number of a nested closure.
func isClosureSuffix(part string) bool {
	rest := strings.TrimLeft(part, "0123456789")
	if rest == part {
		for _, prefix := range []string{"func", "gowrap", "deferwrap"} {
			if digits, ok := strings.CutPrefix(part, prefix); ok && digits != "" && strings.TrimLeft(digits, "0123456789") == "" {
				return true
			}
		}
		return false
	}
	return rest == ""
}
