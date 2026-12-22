package lib

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A request that left and was never answered counts in its bucket all the
// same: Discord may have counted it.
func TestUnansweredRequestSpendsItsBucket(t *testing.T) {
	remaining := 1
	fake := &fakeDiscord{answer: bucketOfFive(&remaining, "0.500")}
	q := newTestQueue(fake)
	q.send(t, "GET", reserveRoute, "") // 1 left of 5
	answered := q.processor
	q.processor = func(context.Context, *QueueItem) (*http.Response, error) { return nil, errors.New("timed out") }
	done, _ := q.queueHeld(context.Background(), reserveRoute, "0", "")
	<-done
	q.processor = answered

	start := time.Now()
	q.send(t, "GET", reserveRoute, "")
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Errorf("sent %v into a bucket the unanswered request emptied", d)
	}
}
