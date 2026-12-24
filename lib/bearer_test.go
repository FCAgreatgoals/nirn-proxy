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

// Each bearer token has its own global limit.
func TestBearerTokensDoNotShareAGlobalLimit(t *testing.T) {
	m := NewQueueManager(16, 16)
	var queues []*RequestQueue
	for _, token := range []string{"Bearer a", "Bearer b"} {
		q, err := m.getOrCreateBearerQueue(token)
		if err != nil {
			t.Fatal(err)
		}
		queues = append(queues, q)
	}
	for i := 0; i < 50; i++ {
		if wait, _ := queues[0].tryGlobal(t.Context(), noReserve); wait > 0 {
			t.Fatalf("request %d of the first token refused", i+1)
		}
	}
	if wait, _ := queues[1].tryGlobal(t.Context(), noReserve); wait > 0 {
		t.Error("the second token waits for the first")
	}
}
