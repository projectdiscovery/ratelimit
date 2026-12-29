package ratelimit

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A zero-value AutoLimiter (no WithMaxCount/WithDuration) used to panic with
// "non-positive interval for NewTicker" on the first Take of a missing key:
// createOrDefault passed the zero defaults straight into New. Auto creation
// must refuse with an error instead.
func TestAutoLimiterTakeWithZeroValueDefaults(t *testing.T) {
	limiter := NewAutoLimiter(context.Background())
	err := limiter.Take("key1")
	require.Error(t, err)

	// a configured default still auto-creates
	limiter = NewAutoLimiter(context.Background(), WithMaxCount(10), WithDuration(time.Second))
	require.NoError(t, limiter.Take("key1"))

	// unlimited default still auto-creates
	limiter = NewAutoLimiter(context.Background(), WithUnlimited())
	require.NoError(t, limiter.Take("key1"))
}

// MultiLimiter.Stop stopped the bucket but kept it in the map: re-adding the
// key failed with ErrKeyAlreadyExists forever, and Take on the key sailed
// through the dead bucket without limiting. Stop must remove the key, as
// AutoLimiter.Stop already does.
func TestMultiLimiterStopRemovesKey(t *testing.T) {
	m, err := NewMultiLimiter(context.Background(), &Options{Key: "k", MaxCount: 5, Duration: time.Second})
	require.NoError(t, err)

	m.Stop("k")

	// the key can be added again after Stop
	require.NoError(t, m.Add(&Options{Key: "k", MaxCount: 5, Duration: time.Second}))

	// Take on an unknown key reports it instead of passing through
	m.Stop("k")
	require.ErrorIs(t, m.Take("k"), ErrKeyMissing)
}

// SetDuration and SetLimit on a LeakyBucket limiter read and wrote
// limiter.interval without synchronization. Detectable with -race.
func TestLeakyBucketSetDurationSetLimitRace(t *testing.T) {
	limiter := NewLeakyBucket(context.Background(), 100, time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				limiter.SetDuration(time.Duration(j%5+1) * time.Millisecond)
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 500; j++ {
				limiter.SetLimit(uint(j%100 + 1))
			}
		}()
	}
	wg.Wait()
}

// Validate on a nil *Options dereferenced the receiver and panicked; it must
// report the missing options as an error.
func TestNilOptionsValidate(t *testing.T) {
	_, err := NewMultiLimiter(context.Background(), nil)
	require.Error(t, err)

	var opts *Options
	require.Error(t, opts.Validate())
}

func TestLimitAboveMaxUint32IsCapped(t *testing.T) {
	if uint64(^uint(0)) <= math.MaxUint32 {
		t.Skip("uint cannot hold a limit above math.MaxUint32")
	}
	// Convert through a variable: a constant above math.MaxUint32 cannot convert to a 32-bit uint.
	above := uint64(math.MaxUint32) + 2
	max := uint(above) // wraps to 1 when truncated to uint32

	limiter := New(context.Background(), max, time.Hour)
	defer limiter.Stop()
	require.Equal(t, uint(math.MaxUint32), limiter.GetLimit())
	limiter.Take()
	require.True(t, limiter.CanTake(), "a capped limit must leave tokens after one Take")

	limiter.SetLimit(max)
	require.Equal(t, uint(math.MaxUint32), limiter.GetLimit())

	leaky := NewLeakyBucket(context.Background(), max, time.Hour)
	defer leaky.Stop()
	require.Equal(t, uint(math.MaxUint32), leaky.GetLimit())
}
