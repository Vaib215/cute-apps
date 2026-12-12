package tg

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/pool"
	"github.com/gotd/td/rpc"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
)

// isTransient reports whether err is a network-level failure or timeout after
// which the same request can simply be sent again. Every request this package
// sends is idempotent or deduplicated by Telegram (sendMedia carries a fixed
// random_id), so resending is safe.
func isTransient(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if tgerr.Is(err, tg.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if rpcErr, ok := tgerr.As(err); ok {
		// -503 "Timeout" and 5xx internal errors are retryable per
		// https://core.telegram.org/api/errors.
		return rpcErr.Code == -503 || rpcErr.Code >= 500
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, pool.ErrConnDead) ||
		errors.Is(err, rpc.ErrEngineClosed) ||
		errors.Is(err, rpc.ErrResultLost)
}

// retryMiddleware resends requests that failed transiently (connection
// dropped, timeout, 5xx) with capped exponential backoff. Flood waits are
// handled by the floodwait middleware inside it.
type retryMiddleware struct {
	attempts int
	base     time.Duration
	max      time.Duration
	log      *slog.Logger
}

func (m retryMiddleware) Handle(next tg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		d := m.base
		for attempt := 1; ; attempt++ {
			err := next.Invoke(ctx, input, output)
			if err == nil || attempt >= m.attempts || !isTransient(ctx, err) {
				return err
			}
			m.log.Debug("tg: transient error, retrying", "attempt", attempt, "backoff", d, "err", err)
			if err := sleep(ctx, d); err != nil {
				return err
			}
			d = min(d*2, m.max)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// limiter is a token bucket: up to burst actions at once, then one every
// interval. Used for message-producing calls (send, pin, delete), which
// Telegram limits for bots to about 20 per minute per chat.
type limiter struct {
	mu       sync.Mutex
	interval time.Duration
	burst    float64
	tokens   float64
	last     time.Time
	now      func() time.Time
}

func newLimiter(interval time.Duration, burst int) *limiter {
	return &limiter{interval: interval, burst: float64(burst), tokens: float64(burst), now: time.Now}
}

// reserve takes a token and returns how long to wait before using it.
func (l *limiter) reserve() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if !l.last.IsZero() {
		l.tokens = min(l.burst, l.tokens+float64(now.Sub(l.last))/float64(l.interval))
	}
	l.last = now
	l.tokens--
	if l.tokens >= 0 {
		return 0
	}
	return time.Duration(-l.tokens * float64(l.interval))
}

// cancel returns a token taken by reserve whose wait was abandoned.
func (l *limiter) cancel() {
	l.mu.Lock()
	l.tokens = min(l.burst, l.tokens+1)
	l.mu.Unlock()
}

func (l *limiter) Wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := l.reserve()
	if d == 0 {
		return nil
	}
	if err := sleep(ctx, d); err != nil {
		l.cancel()
		return err
	}
	return nil
}
