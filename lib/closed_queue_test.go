package lib

import (
	"context"
	"testing"
	"time"
)

// A request that meets a queue closed under it, swept or evicted, is answered
// a 429 to retry, instead of hanging for as long as its client waits.
func TestRequestOnAClosedQueueIsAnswered(t *testing.T) {
	for _, reserve := range []string{"0", "30"} {
		q := newTestQueue(&fakeDiscord{})
		q.send(t, "GET", reserveRoute, "")
		for _, ch := range q.queues {
			close(ch.ch)
			close(ch.bulk)
		}
		done, rec := q.queueHeld(context.Background(), reserveRoute, reserve, "")
		select {
		case err := <-done:
			if err == nil || rec.Code != 429 {
				t.Errorf("reserve %s: status %d, error %v", reserve, rec.Code, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("reserve %s: never answered", reserve)
		}
	}
}
