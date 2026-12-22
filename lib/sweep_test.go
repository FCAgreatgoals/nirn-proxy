package lib

import (
	"context"
	"testing"
	"time"
)

// A queue unused for a while but still holding a bucket shut, or a request
// back, survives the sweep: a new one would know nothing and send at once.
func TestSweepSparesAQueueThatStillHolds(t *testing.T) {
	remaining := 0
	fake := &fakeDiscord{answer: bucketOfFive(&remaining, "60")}
	q := newTestQueue(fake)
	q.send(t, "GET", reserveRoute, "") // nothing left for a minute
	age := func() {
		q.Lock()
		for _, ch := range q.queues {
			ch.lastUsed = time.Now().Add(-time.Hour)
		}
		q.Unlock()
	}
	time.Sleep(50 * time.Millisecond) // the answer is back before the bucket closes
	age()
	q.sweep()
	if len(q.queues) != 1 {
		t.Fatal("swept a queue whose bucket is still empty")
	}

	idle := newTestQueue(&fakeDiscord{})
	idle.send(t, "GET", reserveRoute, "")
	time.Sleep(50 * time.Millisecond)
	for _, ch := range idle.queues {
		ch.lastUsed = time.Now().Add(-time.Hour)
	}
	idle.sweep()
	if len(idle.queues) != 0 {
		t.Error("an idle queue was not swept")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done, _ := q.queueHeld(ctx, reserveRoute, "30", "")
	time.Sleep(50 * time.Millisecond)
	age()
	q.sweep()
	select {
	case err := <-done:
		t.Errorf("a held request was dropped by the sweep: %v", err)
	default:
	}
	cancel()
	<-done
}
