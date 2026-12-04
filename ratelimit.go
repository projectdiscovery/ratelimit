package ratelimit

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// ErrLimiterStopped is returned by TakeContext when the limiter stopped before a token was taken.
var ErrLimiterStopped = errors.New("limiter stopped")

// Limiter allows a burst of request during the defined duration
//
// The default (None) strategy is a fixed-window limiter: up to maxCount tokens
// are available per interval and the budget is refilled in a burst when the
// window rolls over. It is served entirely from a small mutex-guarded counter,
// so Take is a couple of field operations on the hot path. The previous design
// delivered one token per call over an unbuffered channel fed by a dedicated
// background goroutine, which charged every caller a goroutine handoff and
// scheduler wakeup and spawned a goroutine per limiter. That overhead dominates
// once tools push tens of thousands of Take calls per second across many
// workers, so it has been removed.
type Limiter struct {
	unlimited *unlimitedLimiter
	strategy  Strategy

	// maxCount is the number of tokens granted per interval. It is atomic so
	// reads and non-zero updates do not need to acquire mu.
	maxCount atomic.Uint32
	interval time.Duration

	// mu guards the fixed-window state for the None strategy.
	mu      sync.Mutex
	count   uint32        // tokens remaining in the current window
	next    time.Time     // end of the current window (when count refills)
	changed chan struct{} // closed when waiters need to recalculate their wait

	ctx context.Context
	// done is closed by Stop to release any waiter blocked in Take.
	done       chan struct{}
	stopOnce   sync.Once
	cancelFunc context.CancelFunc

	// wraps uber's leaky bucket limiter sizing it to the desired tokens per duration
	leakyBucketLimiter *rate.Limiter
}

// unlimitedLimiter creates a finite bucket only when a caller changes its settings.
// Its mutex protects initialization and Stop; Take never holds it while waiting.
type unlimitedLimiter struct {
	mu      sync.Mutex
	finite  *Limiter
	stopped bool
}

func (u *unlimitedLimiter) bucket() *Limiter {
	u.mu.Lock()
	defer u.mu.Unlock()

	return u.finite
}

// Called with unlimited.mu held. Preserve the initial burst until the first refill.
func (limiter *Limiter) initUnlimitedBucket() *Limiter {
	u := limiter.unlimited
	if u.finite == nil && !u.stopped {
		u.finite = New(limiter.ctx, math.MaxUint32, limiter.interval)
		u.finite.SetLimit(limiter.GetLimit())
	}

	return u.finite
}

// Take one token from the bucket. Take also returns once the limiter stops;
// use TakeContext to tell that return from a token.
func (limiter *Limiter) Take() {
	_ = limiter.TakeContext(context.Background())
}

// TakeContext takes one token from the bucket, returns ErrLimiterStopped once the
// limiter stops, or returns when ctx is canceled.
func (limiter *Limiter) TakeContext(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if limiter.unlimited != nil {
		if finite := limiter.unlimited.bucket(); finite != nil {
			return finite.TakeContext(ctx)
		}

		return nil
	}
	if limiter.strategy == LeakyBucket {
		// A limit of 0 means unlimited, as with NewUnlimited.
		if limiter.maxCount.Load() == 0 {
			return nil
		}
		if limiter.ctx.Err() != nil {
			return ErrLimiterStopped
		}
		waitCtx, cancel := context.WithCancel(ctx)
		stopWait := context.AfterFunc(limiter.ctx, cancel)
		defer func() {
			stopWait()
			cancel()
		}()
		if err := limiter.leakyBucketLimiter.Wait(waitCtx); err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			if limiter.ctx.Err() != nil {
				return ErrLimiterStopped
			}
			return err
		}
		return nil
	}

	var limiterDone <-chan struct{}
	if limiter.ctx != nil {
		limiterDone = limiter.ctx.Done()
	}
	callerDone := ctx.Done()
	for {
		limiter.mu.Lock()
		maxCount := limiter.maxCount.Load()
		if maxCount == 0 {
			limiter.mu.Unlock()
			return nil
		}
		select {
		case <-callerDone:
			limiter.mu.Unlock()
			return context.Cause(ctx)
		case <-limiterDone:
			limiter.mu.Unlock()
			return ErrLimiterStopped
		case <-limiter.done:
			limiter.mu.Unlock()
			return ErrLimiterStopped
		default:
		}
		now := time.Now()
		switch {
		case limiter.next.IsZero():
			// first take in this window; the initial budget is already set
			limiter.next = now.Add(limiter.interval)
		case !now.Before(limiter.next):
			// one or more windows elapsed, refill to the cap. Advance from the
			// previous boundary to avoid drift, snapping forward if the limiter
			// sat idle for longer than a full window.
			limiter.count = maxCount
			limiter.next = limiter.next.Add(limiter.interval)
			if now.After(limiter.next) {
				limiter.next = now.Add(limiter.interval)
			}
		}
		if limiter.count > 0 {
			limiter.count--
			limiter.mu.Unlock()
			return nil
		}
		wait := time.Until(limiter.next)
		if limiter.changed == nil {
			limiter.changed = make(chan struct{})
		}
		changed := limiter.changed
		limiter.mu.Unlock()

		if wait <= 0 {
			continue
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-changed:
			timer.Stop()
		case <-callerDone:
			timer.Stop()
			return context.Cause(ctx)
		case <-limiterDone:
			timer.Stop()
			return ErrLimiterStopped
		case <-limiter.done:
			timer.Stop()
			return ErrLimiterStopped
		}
	}
}

// CanTake checks if the rate limiter has any token
func (limiter *Limiter) CanTake() bool {
	if limiter.unlimited != nil {
		if finite := limiter.unlimited.bucket(); finite != nil {
			return finite.CanTake()
		}

		return true
	}
	if limiter.maxCount.Load() == 0 {
		return true
	}

	if limiter.strategy == LeakyBucket {
		return limiter.leakyBucketLimiter.Tokens() > 0
	}
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	// a rolled-over window will refill on the next take
	if !limiter.next.IsZero() && !time.Now().Before(limiter.next) {
		return true
	}
	return limiter.count > 0
}

// GetLimit returns current rate limit per given duration
func (limiter *Limiter) GetLimit() uint {
	return uint(limiter.maxCount.Load())
}

// SetLimit changes the rate limit. Burst buckets apply it at the next refill.
// A limit of 0 means unlimited: Take never waits until a non-zero limit is set.
// On an unlimited limiter, it starts a finite bucket with a 1 ms interval unless
// SetDuration has already changed the interval.
func (limiter *Limiter) SetLimit(max uint) {
	if limiter.unlimited != nil {
		limiter.unlimited.mu.Lock()
		defer limiter.unlimited.mu.Unlock()

		limiter.maxCount.Store(uint32(max))

		if finite := limiter.initUnlimitedBucket(); finite != nil {
			finite.SetLimit(max)
		}

		return
	}

	limiter.maxCount.Store(uint32(max))
	if limiter.strategy == LeakyBucket {
		limiter.leakyBucketLimiter.SetLimit(leakyBucketRate(max, limiter.interval))
		limiter.leakyBucketLimiter.SetBurst(int(max))
	} else if uint32(max) == 0 {
		limiter.mu.Lock()
		limiter.wakeWaiters()
		limiter.mu.Unlock()
	}
}

// SetDuration changes the refill interval. For burst buckets, it panics if d is not positive.
// On an unlimited limiter, it starts a finite bucket using the current limit.
func (limiter *Limiter) SetDuration(d time.Duration) {
	if limiter.unlimited != nil {
		limiter.unlimited.mu.Lock()
		defer limiter.unlimited.mu.Unlock()

		if d <= 0 {
			panic("non-positive interval for Ticker.Reset")
		}
		limiter.interval = d

		if finite := limiter.initUnlimitedBucket(); finite != nil {
			finite.SetDuration(d)
		}

		return
	}

	if limiter.strategy == LeakyBucket {
		limiter.interval = d
		limiter.leakyBucketLimiter.SetLimit(leakyBucketRate(limiter.GetLimit(), d))
		return
	}
	if d <= 0 {
		panic("non-positive interval for Ticker.Reset")
	}
	limiter.mu.Lock()
	limiter.interval = d
	limiter.next = time.Now().Add(d)
	limiter.wakeWaiters()
	limiter.mu.Unlock()
}

// wakeWaiters is called with mu held.
func (limiter *Limiter) wakeWaiters() {
	if limiter.changed != nil {
		close(limiter.changed)
		limiter.changed = nil
	}
}

// Stop the rate limiter releasing any waiter blocked in Take
func (limiter *Limiter) Stop() {
	if limiter.unlimited != nil {
		limiter.unlimited.mu.Lock()
		defer limiter.unlimited.mu.Unlock()

		limiter.unlimited.stopped = true
		if limiter.unlimited.finite != nil {
			limiter.unlimited.finite.Stop()
		}

		return
	}

	if limiter.strategy == LeakyBucket {
		if limiter.cancelFunc != nil {
			limiter.cancelFunc()
		}
		return
	}
	limiter.stopOnce.Do(func() {
		if limiter.done != nil {
			close(limiter.done)
		}
	})
}

// New creates a new limiter instance with the tokens amount and the interval.
// It panics if duration is not positive. A max of 0 means unlimited: Take never
// waits and CanTake returns true, as with NewUnlimited, until SetLimit sets a
// non-zero limit. GetLimit still reports 0.
func New(ctx context.Context, max uint, duration time.Duration) *Limiter {
	if duration <= 0 {
		panic("non-positive interval for NewTicker")
	}
	limiter := &Limiter{
		strategy: None,
		interval: duration,
		ctx:      ctx,
		done:     make(chan struct{}),
	}

	limiter.maxCount.Store(uint32(max))
	limiter.count = uint32(max)
	limiter.next = time.Now().Add(duration)
	return limiter
}

// NewUnlimited creates a limiter whose Take never waits and CanTake returns true
// until SetLimit or SetDuration is called.
// It creates no timer, token channel, or background goroutine until SetLimit or
// SetDuration configures a finite bucket. GetLimit initially returns math.MaxUint32.
func NewUnlimited(ctx context.Context) *Limiter {
	limiter := &Limiter{
		unlimited: &unlimitedLimiter{},
		ctx:       ctx,
		interval:  time.Millisecond,
	}

	limiter.maxCount.Store(math.MaxUint32)

	return limiter
}

// NewLeakyBucket creates a limiter that uses golang.org/x/time/rate. A max of 0
// means unlimited, as with New.
func NewLeakyBucket(ctx context.Context, max uint, duration time.Duration) *Limiter {
	internalctx, cancel := context.WithCancel(ctx)
	limiter := &Limiter{
		strategy:           LeakyBucket,
		leakyBucketLimiter: rate.NewLimiter(leakyBucketRate(max, duration), int(max)),
		ctx:                internalctx,
		cancelFunc:         cancel,
	}

	limiter.maxCount.Store(uint32(max))
	limiter.interval = duration

	return limiter
}

func leakyBucketRate(max uint, duration time.Duration) rate.Limit {
	if duration <= 0 {
		return rate.Inf
	}
	return rate.Limit(float64(max) / duration.Seconds())
}
