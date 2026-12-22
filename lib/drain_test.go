package lib

import (
	"context"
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
