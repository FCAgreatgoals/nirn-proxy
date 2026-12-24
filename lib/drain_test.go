package lib

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// On shutdown, what would wait is told to come back, rather than cut off when
// the process exits.
func TestShutdownAnswersWaitingRequests(t *testing.T) {
	remaining := 0
	fake := &fakeDiscord{answer: bucketOfFive(&remaining, "60")}
	q := newTestQueue(fake)
	m := NewQueueManager(16, 16)
	q.draining = m.draining
	q.send(t, "GET", reserveRoute, "")
	held, heldRec := q.queueHeld(context.Background(), reserveRoute, "30", "")
	ordinary, ordinaryRec := q.queueHeld(context.Background(), reserveRoute, "0", "")
	time.Sleep(50 * time.Millisecond)
	m.Shutdown()
	for _, done := range []chan error{held, ordinary} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("still waiting after the shutdown")
		}
	}
	if heldRec.Code != 429 || ordinaryRec.Code != 429 {
		t.Errorf("status %d and %d, want 429", heldRec.Code, ordinaryRec.Code)
	}
	if fake.count() != 1 {
		t.Errorf("%d requests reached Discord", fake.count())
	}
}

// The same goes for those the global limit holds, which their bucket's queue
// is busy waiting for.
func TestShutdownAnswersRequestsHeldByTheGlobalLimit(t *testing.T) {
	fake := &fakeDiscord{}
	q := newTestQueue(fake)
	m := NewQueueManager(16, 16)
	q.draining = m.draining
	lockGlobal(q.globalLockedUntil, time.Now().Add(5*time.Second))
	first, firstRec := q.queueHeld(context.Background(), reserveRoute, "0", "")
	time.Sleep(20 * time.Millisecond)
	second, secondRec := q.queueHeld(context.Background(), reserveRoute, "0", "")
	time.Sleep(30 * time.Millisecond)
	m.Shutdown()
	for _, done := range []chan error{first, second} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("still waiting after the shutdown")
		}
	}
	if firstRec.Code != 429 || secondRec.Code != 429 || fake.count() != 0 {
		t.Errorf("status %d and %d, %d requests reached Discord", firstRec.Code, secondRec.Code, fake.count())
	}
	if after := firstRec.Header().Get("retry-after"); after != "5" {
		t.Errorf("told to come back in %s s, want 5", after)
	}

	// One that has nothing to wait for still goes.
	atomic.StoreInt64(q.globalLockedUntil, 0)
	if rec := q.send(t, "GET", reserveRoute, ""); rec.Code != 200 {
		t.Errorf("a request free to go got %d", rec.Code)
	}
}
