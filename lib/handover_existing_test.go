package lib

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// A route found to share a bucket that already has its queue tells that queue
// what its answer said: the bucket it emptied stays shut there too.
func TestQueueOfAKnownBucketTakesWhatAnotherRouteLearned(t *testing.T) {
	const first, second = "/api/v10/guilds/203039963636301824/preview", "/api/v10/guilds/203039963636301824/vanity-url"
	fake := &fakeDiscord{answer: func(req *http.Request, _ []byte) (int, http.Header, string) {
		h := http.Header{}
		h.Set("X-RateLimit-Limit", "5")
		h.Set("X-RateLimit-Remaining", "4")
		if strings.HasSuffix(req.URL.Path, "vanity-url") {
			h.Set("X-RateLimit-Remaining", "0")
		}
		h.Set("X-RateLimit-Reset-After", "0.400")
		h.Set("X-RateLimit-Bucket", "test-known-bucket")
		return 200, h, "{}"
	}}
	q := newTestQueue(fake)
	q.send(t, "GET", first, "")
	time.Sleep(30 * time.Millisecond)
	q.send(t, "GET", second, "")
	time.Sleep(30 * time.Millisecond)
	if routeOf("GET", first, "") != routeOf("GET", second, "") {
		t.Fatal("the two routes do not share a queue")
	}
	q.send(t, "GET", second, "")
	if gap := fake.call(2).at.Sub(fake.call(1).at); gap < 400*time.Millisecond {
		t.Errorf("sent %v after the bucket emptied", gap)
	}
}
