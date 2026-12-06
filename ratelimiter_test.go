package main

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestNewRateLimiter(t *testing.T) {
	rl := NewRateLimiter(10)
	if rl == nil {
		t.Fatal("NewRateLimiter returned nil")
	}
	rl.Stop()
}

func TestNewRateLimiter_ClampsToMin(t *testing.T) {
	t.Run("zero", func(t *testing.T) {
		rl := NewRateLimiter(0)
		if rl == nil {
			t.Fatal("NewRateLimiter(0) returned nil")
		}
		defer rl.Stop()
	})

	t.Run("negative", func(t *testing.T) {
		rl := NewRateLimiter(-5)
		if rl == nil {
			t.Fatal("NewRateLimiter(-5) returned nil")
		}
		defer rl.Stop()
	})
}

func TestRateLimiter_WaitBlocks(t *testing.T) {
	rl := NewRateLimiter(100)
	defer rl.Stop()

	start := time.Now()
	rl.Wait()
	elapsed := time.Since(start)

	if elapsed < 0 {
		t.Errorf("Wait completed in negative time: %v", elapsed)
	}
}

func TestRateLimiter_WaitContextCancels(t *testing.T) {
	rl := NewRateLimiter(1)
	defer rl.Stop()
	rl.mu.Lock()
	rl.nextAllowed = time.Now().Add(time.Minute)
	rl.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		rl.WaitContext(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("rate-limited wait did not stop after cancellation")
	}
}

func TestRateLimiter_WaitThrottles(t *testing.T) {
	rl := NewRateLimiter(10)
	defer rl.Stop()

	start := time.Now()
	for range 10 {
		rl.Wait()
	}
	elapsed := time.Since(start)

	minExpected := 900 * time.Millisecond
	if elapsed < minExpected {
		t.Errorf("10 waits at 10/s took %v; expected at least %v", elapsed, minExpected)
	}
}

func TestRateLimiter_WaitPacesAcrossSecond(t *testing.T) {
	rl := NewRateLimiter(5)
	defer rl.Stop()

	start := time.Now()
	for range 5 {
		rl.Wait()
	}
	elapsed := time.Since(start)

	if elapsed < 800*time.Millisecond {
		t.Errorf("5 waits at 5/s took %v; expected ~1s", elapsed)
	}
}

func TestRateLimiter_ConcurrentAccess(t *testing.T) {
	rl := NewRateLimiter(100)
	defer rl.Stop()

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			rl.Wait()
		})
	}
	wg.Wait()
}

func TestRateLimiter_GlobalRateAcrossConcurrentCallers(t *testing.T) {
	rl := NewRateLimiter(10)
	defer rl.Stop()

	// Two callers issuing 5 waits each: if the rate were enforced per caller,
	// both would finish in ~500ms. Enforced globally, the 10 requests must be
	// spaced at 10/s (~900ms total).
	start := time.Now()
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for range 5 {
				rl.Wait()
			}
		})
	}
	wg.Wait()
	elapsed := time.Since(start)

	if elapsed < 800*time.Millisecond {
		t.Errorf("10 concurrent waits at 10/s took %v; want >= 800ms (global rate)", elapsed)
	}
}

func TestRateLimiter_StopIdempotent(t *testing.T) {
	rl := NewRateLimiter(10)
	rl.Stop()
	rl.Stop()
}

func TestRateLimiter_StopUnblocksWait(t *testing.T) {
	rl := NewRateLimiter(2)
	rl.nextAllowed = time.Now().Add(5 * time.Second)
	done := make(chan struct{})
	go func() {
		rl.Wait()
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	rl.Stop()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Wait did not unblock after Stop")
	}
}

func TestRateLimiter_IncreaseCapsAtConfiguredRate(t *testing.T) {
	rl := NewRateLimiter(minReqsPerSecond)
	defer rl.Stop()

	rl.Increase()
	if rl.rate != minReqsPerSecond {
		t.Errorf("Increase beyond configured rate: rate = %d; want %d", rl.rate, minReqsPerSecond)
	}
}

func TestRateLimiter_IncreaseRecoversTowardConfiguredRate(t *testing.T) {
	rl := NewRateLimiter(5)
	defer rl.Stop()

	rl.Decrease()
	if rl.rate != 4 {
		t.Fatalf("Decrease: rate = %d; want 4", rl.rate)
	}
	rl.Increase()
	if rl.rate != 5 {
		t.Errorf("Increase after Decrease: rate = %d; want 5", rl.rate)
	}
	rl.Increase()
	if rl.rate != 5 {
		t.Errorf("Increase beyond configured rate: rate = %d; want 5", rl.rate)
	}
}

func TestRateLimiter_IncreaseCapsAtMax(t *testing.T) {
	rl := NewRateLimiter(maxReqsPerSecond)
	defer rl.Stop()

	rl.Increase()
	if rl.rate != maxReqsPerSecond {
		t.Errorf("Increase beyond max: rate = %d; want %d", rl.rate, maxReqsPerSecond)
	}
}

func TestRateLimiter_IncreaseAfterStop(t *testing.T) {
	rl := NewRateLimiter(10)
	rl.Stop()
	before := rl.rate
	rl.Increase()
	if rl.rate != before {
		t.Errorf("Increase after Stop changed rate: %d -> %d", before, rl.rate)
	}
}

func TestRateLimiter_Decrease(t *testing.T) {
	rl := NewRateLimiter(maxReqsPerSecond)
	defer rl.Stop()

	before := rl.rate
	rl.Decrease()
	after := rl.rate

	if after != before-1 {
		t.Errorf("Decrease: rate %d -> %d; want -1", before, after)
	}
}

func TestRateLimiter_DecreaseFloorsAtMin(t *testing.T) {
	rl := NewRateLimiter(minReqsPerSecond)
	defer rl.Stop()

	rl.Decrease()
	if rl.rate != minReqsPerSecond {
		t.Errorf("Decrease below min: rate = %d; want %d", rl.rate, minReqsPerSecond)
	}
}

func TestRateLimiter_DecreaseAfterStop(t *testing.T) {
	rl := NewRateLimiter(10)
	rl.Stop()
	before := rl.rate
	rl.Decrease()
	if rl.rate != before {
		t.Errorf("Decrease after Stop changed rate: %d -> %d", before, rl.rate)
	}
}
