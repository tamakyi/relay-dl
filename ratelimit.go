package main

import (
	"context"
	"sync"
	"time"
)

// bucket is a simple token bucket used to throttle outbound bytes.
// A nil bucket means "no limit".
type bucket struct {
	mu     sync.Mutex
	rate   float64 // bytes per second
	burst  float64 // max tokens, at least one read buffer
	tokens float64
	last   time.Time
}

func newBucket(bytesPerSec float64) *bucket {
	if bytesPerSec <= 0 {
		return nil
	}
	burst := bytesPerSec
	if burst < 128*1024 {
		burst = 128 * 1024
	}
	return &bucket{rate: bytesPerSec, burst: burst, tokens: burst, last: time.Now()}
}

// wait blocks until n bytes worth of tokens are available or ctx is done.
func (b *bucket) wait(ctx context.Context, n int) error {
	if b == nil || n <= 0 {
		return nil
	}
	for {
		b.mu.Lock()
		now := time.Now()
		b.tokens += now.Sub(b.last).Seconds() * b.rate
		if b.tokens > b.burst {
			b.tokens = b.burst
		}
		b.last = now
		if b.tokens >= float64(n) {
			b.tokens -= float64(n)
			b.mu.Unlock()
			return nil
		}
		deficit := float64(n) - b.tokens
		d := time.Duration(deficit / b.rate * float64(time.Second))
		b.mu.Unlock()
		if d < 5*time.Millisecond {
			d = 5 * time.Millisecond
		}
		if d > time.Second {
			d = time.Second
		}
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}
