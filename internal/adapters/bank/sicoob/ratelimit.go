package sicoob

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// O Sicoob limita a API Pix a 5 req/s por aplicação; ficamos abaixo.
	defaultRatePerSecond = 4.0
	defaultBurst         = 4
	defaultMaxRetries    = 2
	backoffBase          = 300 * time.Millisecond
	maxRetryAfterWait    = 30 * time.Second
)

type sleepFunc func(ctx context.Context, d time.Duration) error

func realSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// tokenBucket is a process-wide limiter: the Sicoob limit is per application
// (platform), not per tenant.
type tokenBucket struct {
	mu           sync.Mutex
	tokens       float64
	capacity     float64
	refillPerSec float64
	last         time.Time
	now          func() time.Time
}

func (tb *tokenBucket) reserve() time.Duration {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	now := tb.now()
	if tb.last.IsZero() {
		tb.last = now
	}
	if elapsed := now.Sub(tb.last).Seconds(); elapsed > 0 {
		tb.tokens = math.Min(tb.capacity, tb.tokens+elapsed*tb.refillPerSec)
	}
	tb.last = now
	var wait time.Duration
	if tb.tokens < 1 && tb.refillPerSec > 0 {
		wait = time.Duration((1 - tb.tokens) / tb.refillPerSec * float64(time.Second))
	}
	tb.tokens--
	return wait
}

func (tb *tokenBucket) wait(ctx context.Context, sleep sleepFunc) error {
	if d := tb.reserve(); d > 0 {
		return sleep(ctx, d)
	}
	return nil
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

func parseRetryAfter(h string, now time.Time) (time.Duration, bool) {
	h = strings.TrimSpace(h)
	if h == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(h); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(h); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
		return 0, true
	}
	return 0, false
}

// retryDelay honours Retry-After (capped) and otherwise backs off exponentially.
func retryDelay(attempt int, retryAfter time.Duration, has bool) time.Duration {
	if has {
		if retryAfter > maxRetryAfterWait {
			return maxRetryAfterWait
		}
		return retryAfter
	}
	return backoffBase << attempt
}
