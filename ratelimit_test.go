package ratelimit

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRateLimit(t *testing.T) {
	t.Run("Standard Rate Limit", func(t *testing.T) {
		expected := time.Duration(15 * time.Second)
		limiter := New(context.Background(), 10, expected)
		require.NotNil(t, limiter)
		var count int
		start := time.Now()
		for i := 0; i < 10; i++ {
			limiter.Take()
			count++
		}
		took := time.Since(start).Nanoseconds()
		require.Equal(t, count, 10)
		require.Less(t, took, expected.Nanoseconds())
		// take another one above max
		limiter.Take()
		took = time.Since(start).Nanoseconds()
		// Runtime timers may wake fractionally before their nominal deadline on
		// some platforms. A small tolerance still proves that the full refill
		// window was enforced without making CI depend on timer granularity.
		require.GreaterOrEqual(t, took, (expected - 10*time.Millisecond).Nanoseconds())
	})

	t.Run("Unlimited Rate Limit", func(t *testing.T) {
		limiter := NewUnlimited(context.Background())
		require.NotNil(t, limiter)
		var count int
		start := time.Now()
		for i := 0; i < 1000; i++ {
			limiter.Take()
			count++
		}
		took := time.Since(start)
		require.Equal(t, count, 1000)
		require.Lessf(t, took.Nanoseconds(), time.Duration(1*time.Second).Nanoseconds(), "burst rate of unlimited ratelimit is too low")
	})

	t.Run("Concurrent Rate Limit Use", func(t *testing.T) {
		limiter := New(context.Background(), 20, time.Duration(10*time.Second))
		require.NotNil(t, limiter)
		var count int32
		expected := 40
		start := time.Now()
		var wg sync.WaitGroup
		// expected
		// - First burst of 20 go routines at 0 seconds
		// - Second burst of 20 go routines at 10 seconds
		// - Everything should complete right after 10 seconds
		for i := 0; i < expected; i++ {
			wg.Add(1)

			go func() {
				defer wg.Done()

				limiter.Take()
				atomic.AddInt32(&count, 1)
			}()
		}

		wg.Wait()
		limiter.Stop()
		took := time.Since(start)
		require.Equal(t, expected, int(count))
		require.GreaterOrEqualf(t, took, time.Duration(10*time.Second).Nanoseconds(), "ratelimit timeframe mismatch should be > 10s")
		require.LessOrEqualf(t, took, time.Duration(12*time.Second).Nanoseconds(), "ratelimit timeframe mismatch should be < 10s")
	})

	t.Run("Time comparsion", func(t *testing.T) {
		limiter := New(context.TODO(), 100, time.Duration(3)*time.Second)
		// if ratelimit works correctly it should take at least 6 sec to take/consume 201 tokens
		startTime := time.Now()
		for i := 0; i < 201; i++ {
			limiter.Take()
		}
		timetaken := time.Since(startTime)
		expected := time.Duration(6)*time.Second - 50*time.Millisecond
		require.GreaterOrEqualf(t, timetaken.Nanoseconds(), expected.Nanoseconds(), "more tokens sent than expected with ratelimit")
	})

	t.Run("Test Take and CanTake", func(t *testing.T) {
		limiter := New(context.TODO(), 3, time.Hour)

		require.True(t, limiter.CanTake())
		limiter.Take()
		limiter.Take()
		limiter.Take()
		// The token producer decrements its atomic count immediately after the
		// unbuffered handoff. Under the race detector the receiver can resume in
		// that tiny window, so wait for the producer-side accounting to settle.
		require.Eventually(t, func() bool { return !limiter.CanTake() }, time.Second, time.Millisecond)
	})

	t.Run("LeakyBucket", func(t *testing.T) {
		limiter := NewLeakyBucket(context.TODO(), 1, time.Second)

		start := time.Now()
		limiter.Take() // 0
		limiter.Take() // 1s
		limiter.Take() // 2s
		limiter.Take() // 3s
		took := time.Since(start)
		expected := 3 * time.Second
		require.True(t, took >= expected)
	})

	t.Run("LeakyBucket applies max per duration", func(t *testing.T) {
		limiter := NewLeakyBucket(context.Background(), 50, time.Second)
		require.InDelta(t, 50, float64(limiter.leakyBucketLimiter.Limit()), 0.001)

		limiter.SetLimit(25)
		require.InDelta(t, 25, float64(limiter.leakyBucketLimiter.Limit()), 0.001)
		limiter.SetDuration(500 * time.Millisecond)
		require.InDelta(t, 50, float64(limiter.leakyBucketLimiter.Limit()), 0.001)
	})

	t.Run("LeakyBucket observes cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		limiter := NewLeakyBucket(ctx, 1, time.Hour)
		limiter.Take()

		done := make(chan struct{})
		go func() {
			limiter.Take()
			close(done)
		}()
		cancel()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Take remained blocked after limiter context cancellation")
		}
	})

	t.Run("LeakyBucket stop unblocks waiters", func(t *testing.T) {
		limiter := NewLeakyBucket(context.Background(), 1, time.Hour)
		limiter.Take()

		done := make(chan struct{})
		go func() {
			limiter.Take()
			close(done)
		}()
		limiter.Stop()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("Take remained blocked after limiter stop")
		}
	})
}

func TestTakeContextCancellation(t *testing.T) {
	limiter := New(context.Background(), 1, time.Hour)
	t.Cleanup(limiter.Stop)
	limiter.Take()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- limiter.TakeContext(ctx) }()
	select {
	case err := <-result:
		t.Fatalf("TakeContext returned before cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
}

func TestTakeContextAfterStop(t *testing.T) {
	limiter := New(context.Background(), 1, 50*time.Millisecond)
	limiter.Take()
	limiter.Stop()

	// A stopped bucket may still hand out a token a tick until its worker returns.
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		return errors.Is(limiter.TakeContext(ctx), ErrLimiterStopped)
	}, 2*time.Second, 10*time.Millisecond)
}

func TestEmptyBucketStopUnblocksWaiters(t *testing.T) {
	t.Run("Stop", func(t *testing.T) {
		limiter := New(context.Background(), 1, time.Hour)
		limiter.Take()

		result := make(chan error, 1)
		go func() { result <- limiter.TakeContext(context.Background()) }()
		limiter.Stop()

		select {
		case err := <-result:
			require.ErrorIs(t, err, ErrLimiterStopped)
		case <-time.After(time.Second):
			t.Fatal("TakeContext waited for the next refill after Stop")
		}
	})

	t.Run("context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		limiter := New(ctx, 1, time.Hour)
		t.Cleanup(limiter.Stop)
		limiter.Take()

		result := make(chan error, 1)
		go func() { result <- limiter.TakeContext(context.Background()) }()
		cancel()

		select {
		case err := <-result:
			require.ErrorIs(t, err, ErrLimiterStopped)
		case <-time.After(time.Second):
			t.Fatal("TakeContext waited for the next refill after the limiter context was canceled")
		}
	})
}

func TestLeakyBucketTakeContextAfterStop(t *testing.T) {
	limiter := NewLeakyBucket(context.Background(), 1, time.Hour)
	limiter.Take()

	result := make(chan error, 1)
	go func() { result <- limiter.TakeContext(context.Background()) }()
	limiter.Stop()
	require.ErrorIs(t, <-result, ErrLimiterStopped)
	require.ErrorIs(t, limiter.TakeContext(context.Background()), ErrLimiterStopped)
}

func TestLeakyBucketTakeContextCancellation(t *testing.T) {
	limiter := NewLeakyBucket(context.Background(), 1, time.Hour)
	t.Cleanup(limiter.Stop)
	limiter.Take()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() { result <- limiter.TakeContext(ctx) }()
	select {
	case err := <-result:
		t.Fatalf("TakeContext returned before cancellation: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
}
