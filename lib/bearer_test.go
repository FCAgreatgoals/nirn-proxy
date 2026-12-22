package lib

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A bearer token's routes have a queue each: one that is limited does not
// hold the others.
func TestBearerRoutesAreQueuedApart(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Limit", "1")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset-After", "2")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	pointAt(t, srv)
	m := NewQueueManager(16, 16)
	m.serve("GET", "/api/v10/users/@me/connections", "Bearer x")
	start := time.Now()
	m.serve("GET", "/api/v10/users/@me/guilds", "Bearer x")
	if d := time.Since(start); d > time.Second {
		t.Errorf("waited %v on another route's bucket", d)
	}
}
