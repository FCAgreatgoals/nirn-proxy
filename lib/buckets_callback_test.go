package lib

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// answeredWith teaches the proxy the bucket Discord answered a request with.
func answeredWith(method, path, bucket string) {
	header := http.Header{}
	header.Set("X-RateLimit-Bucket", bucket)
	learnBucket(httptest.NewRequest(method, path, nil), routeOf(method, path, ""), header, func(string) {})
}

// Each interaction is answered on its own: a bucket seen on one callback must
// not line up every click of the bot behind the others, with three seconds to
// answer each.
func TestInteractionCallbacksNeverShareAQueue(t *testing.T) {
	const first = "/api/v10/interactions/203039963636301824/aW50ZXJhY3Rpb246first/callback"
	const second = "/api/v10/interactions/203039963636301825/aW50ZXJhY3Rpb246second/callback"
	answeredWith("POST", first, "test-callback-bucket")
	if a, b := routeOf("POST", first, "{}"), routeOf("POST", second, "{}"); a == b {
		t.Errorf("two interactions are answered from one queue, %q", a)
	}
}
