package lib

import (
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Requests already queued when their route's bucket is learned go through the
// bucket's queue too, not beside it: together they never pass its limit.
func TestQueuedRequestsFollowTheirLearnedBucket(t *testing.T) {
	const limit, window = 5, 400 * time.Millisecond
	const path = "/api/v10/guilds/203039963636301825/regions"
	var mu sync.Mutex
	var start time.Time
	used, refused := 0, 0
	fake := &fakeDiscord{answer: func(*http.Request, []byte) (int, http.Header, string) {
		time.Sleep(10 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		if time.Since(start) >= window {
			start, used = time.Now(), 0
		}
		used++
		h := http.Header{}
		h.Set("X-RateLimit-Limit", strconv.Itoa(limit))
		h.Set("X-RateLimit-Remaining", strconv.Itoa(max(0, limit-used)))
		h.Set("X-RateLimit-Reset-After", strconv.FormatFloat((window-time.Since(start)).Seconds(), 'f', 3, 64))
		h.Set("X-RateLimit-Bucket", "test-queued-bucket")
		if used > limit {
			refused++
			return 429, h, "{}"
		}
		return 200, h, "{}"
	}}
	q := newTestQueue(fake)
	t.Cleanup(func() { // for the test to run again in the same process
		learnedBuckets.mu.Lock()
		defer learnedBuckets.mu.Unlock()
		delete(learnedBuckets.queueOf, "test-queued-bucket")
	})
	before := routeOf("GET", path, "")
	var all sync.WaitGroup
	send := func(n int) {
		for range n {
			all.Add(1)
			go func() { defer all.Done(); q.send(t, "GET", path, "") }()
		}
	}
	send(8)
	for end := time.Now().Add(5 * time.Second); routeOf("GET", path, "") == before; {
		if time.Now().After(end) {
			t.Fatal("bucket not learned")
		}
		time.Sleep(time.Millisecond)
	}
	send(8)
	all.Wait()
	if refused > 0 || fake.count() != 16 {
		t.Errorf("%d requests sent, %d refused", fake.count(), refused)
	}
	q.Lock()
	defer q.Unlock()
	for _, ch := range q.queues {
		if n := ch.pending.Load(); n != 0 {
			t.Errorf("%d requests still counted as pending", n)
		}
	}
}
