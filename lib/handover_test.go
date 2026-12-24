package lib

import (
	"net/http"
	"testing"
	"time"
)

// A queue named after a bucket just learned starts from what the queue that
// learned it knows: an emptied bucket stays shut.
func TestQueueOfALearnedBucketInheritsItsState(t *testing.T) {
	fake := &fakeDiscord{answer: func(*http.Request, []byte) (int, http.Header, string) {
		h := http.Header{}
		h.Set("X-RateLimit-Limit", "1")
		h.Set("X-RateLimit-Remaining", "0")
		h.Set("X-RateLimit-Reset-After", "0.300")
		h.Set("X-RateLimit-Bucket", "test-handover-bucket")
		return 200, h, "{}"
	}}
	q := newTestQueue(fake)
	const path = "/api/v10/guilds/203039963636301824/widget.json"
	before := routeOf("GET", path, "")
	q.send(t, "GET", path, "")
	time.Sleep(50 * time.Millisecond)
	if routeOf("GET", path, "") == before {
		t.Fatal("bucket not learned")
	}
	q.send(t, "GET", path, "")
	if gap := fake.call(1).at.Sub(fake.call(0).at); gap < 300*time.Millisecond {
		t.Errorf("sent %v after the bucket emptied", gap)
	}
}
