package lib

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// saturatedQueue is a queue whose bot sends as much as a reserve of 30 leaves
// it: ordinary requests still go, reserved ones never may.
func saturatedQueue(t *testing.T) (*RequestQueue, *fakeDiscord, *globalWindow) {
	fake := &fakeDiscord{answer: func(*http.Request, []byte) (int, http.Header, string) { return 200, http.Header{}, "{}" }}
	q := newTestQueue(fake)
	q.user = &BotUserResponse{Id: "203039963636301824"}
	q.botLimit = 10
	m := NewQueueManager(16, 16)
	m.bindGlobal(q)
	q.send(t, "GET", reserveRoute, "")

	window := m.clusterGlobalRateLimiter.getOrCreate(HashCRC64(q.user.Id), q.botLimit)
	window.mu.Lock()
	window.window = time.Hour // nothing comes back during the test
	n := window.n
	window.mu.Unlock()
	for ; n < 7; n++ {
		window.take(noReserve, time.Now())
	}
	return q, fake, window
}

// A request held by the global limit waits aside like one held by its bucket:
// the ordinary traffic of the same bucket goes on.
func TestRequestHeldOnTheGlobalLimitLetsItsBucketGoOn(t *testing.T) {
	q, fake, _ := saturatedQueue(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	held, _ := q.queueHeld(ctx, reserveRoute, "30", "")
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	start := time.Now()
	go func() { defer close(done); q.send(t, "GET", reserveRoute, "") }()
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("the ordinary request is stuck behind the held one")
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("the ordinary request waited %v", d)
	}
	if fake.count() != 2 {
		t.Errorf("%d requests reached Discord, want the 2 ordinary ones", fake.count())
	}
	cancel()
	if err := <-held; !errors.Is(err, context.Canceled) {
		t.Errorf("held request ended with %v", err)
	}
}

// The max wait bounds a hold on the global limit too.
func TestMaxWaitBoundsAHoldOnTheGlobalLimit(t *testing.T) {
	q, fake, _ := saturatedQueue(t)
	start := time.Now()
	done, rec := q.queueHeld(context.Background(), reserveRoute, "30", "0.5")
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("still held three times past its max wait")
	}
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Errorf("answered after %v", d)
	}
	if rec.Code != 429 || rec.Header().Get("generated-by-proxy") != "true" {
		t.Errorf("status %d, generated-by-proxy %q", rec.Code, rec.Header().Get("generated-by-proxy"))
	}
	if fake.count() != 1 {
		t.Errorf("%d requests reached Discord", fake.count())
	}
}

// The max wait holds while the bucket is empty too: the goroutine that waits
// for its reset still answers the held requests.
func TestMaxWaitHoldsWhileTheBucketIsEmpty(t *testing.T) {
	remaining := 0
	fake := &fakeDiscord{answer: bucketOfFive(&remaining, "3")}
	q := newTestQueue(fake)
	q.send(t, "GET", reserveRoute, "") // nothing left for 3 s

	start := time.Now()
	done, rec := q.queueHeld(context.Background(), reserveRoute, "30", "1")
	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("still held past its max wait")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("answered after %v, though the bucket's reset was known", d)
	}
	if rec.Code != 429 {
		t.Errorf("status %d", rec.Code)
	}
}

// A client that gave up before its turn costs nothing of the global limit.
func TestAbandonedRequestSpendsNothing(t *testing.T) {
	q, fake, window := saturatedQueue(t)
	for i := 0; i < 3; i++ {
		window.take(noReserve, time.Now())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	done, _ := q.queueHeld(ctx, reserveRoute, "0", "")
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(900 * time.Millisecond):
		t.Fatal("still waiting on the global limit after its client gave up")
	}
	if d := time.Since(start); d > 300*time.Millisecond {
		t.Errorf("left after %v", d)
	}
	if fake.count() != 1 {
		t.Errorf("%d requests reached Discord", fake.count())
	}
}

// The bot's first request pays for its identification too, without waiting
// for it when it must not wait.
func TestMaxWaitBoundsTheFirstRequestOfABot(t *testing.T) {
	fake := &fakeDiscord{}
	q := newTestQueue(fake)
	q.user = &BotUserResponse{Id: "203039963636301824"}
	m := NewQueueManager(16, 16)
	m.bindGlobal(q)
	window := m.clusterGlobalRateLimiter.getOrCreate(HashCRC64(q.user.Id), q.botLimit)
	window.lock(time.Now().Add(1500 * time.Millisecond))
	start := time.Now()
	done, rec := q.queueHeld(context.Background(), reserveRoute, "30", "0.5")
	<-done
	if d := time.Since(start); d > 300*time.Millisecond || rec.Code != 429 {
		t.Errorf("status %d after %v", rec.Code, d)
	}
	window.mu.Lock()
	window.lockedUntil = time.Time{}
	window.mu.Unlock()
	q.send(t, "GET", reserveRoute, "")
	window.mu.Lock()
	defer window.mu.Unlock()
	if window.n != 2 {
		t.Errorf("%d requests spent, want the identification and the request", window.n)
	}
}
