package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestUploadQueueFleet(t *testing.T) {
	for _, n := range []int{2, 12, 50} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			q := newUploadQueue()
			var mu sync.Mutex
			var hosts, streams, peak, peakHosts, retries, completed int
			var waited time.Duration
			start := time.Now()
			broken := errors.New("disconnect")
			runTargetsLimited(n, multiUploadStreamCap, func(i int) {
				lanes := uploadStreamBudget(8, n)
				for attempt := 0; attempt < 2; attempt++ {
					err := q.run(t.Context(), lanes, false, func() error {
						mu.Lock()
						waited = max(waited, time.Since(start))
						hosts++
						streams += lanes
						peak = max(peak, streams)
						peakHosts = max(peakHosts, hosts)
						mu.Unlock()
						defer func() { mu.Lock(); hosts--; streams -= lanes; mu.Unlock() }()
						if i == 0 {
							time.Sleep(15 * time.Millisecond)
						} else {
							time.Sleep(2 * time.Millisecond)
						}
						if i%7 == 0 && attempt == 0 {
							return broken
						}
						return nil
					})
					if errors.Is(err, broken) {
						mu.Lock()
						retries++
						mu.Unlock()
						lanes = max(1, lanes/2)
						continue
					}
					if err != nil {
						t.Error(err)
						return
					}
					mu.Lock()
					completed++
					mu.Unlock()
					break
				}
			})
			if peak > 12 || peakHosts > 6 || completed != n || retries != (n+6)/7 || streams != 0 {
				t.Fatal(peak, peakHosts, completed, retries)
			}
			t.Logf("hosts=%d streams=%d retries=%d last start=%s throughput=%.1f targets/s", peakHosts, peak, retries, waited, float64(n)/time.Since(start).Seconds())
		})
	}
}
func TestUploadQueueCancel(t *testing.T) {
	q := newUploadQueue()
	if err := q.bytes.Acquire(t.Context(), multiUploadBytes); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := q.run(ctx, 2, true, func() error { t.Fatal("sent after cancel"); return nil }); !errors.Is(err, ErrCanceled) || time.Since(start) > time.Second {
		t.Fatal(err)
	}
	t.Log("canceled", time.Since(start))
	q.bytes.Release(multiUploadBytes)
	if !q.streams.TryAcquire(12) || !q.hosts.TryAcquire(6) {
		t.Fatal("leaked budget")
	}
}
