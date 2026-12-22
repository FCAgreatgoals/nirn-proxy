package lib

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func (m *QueueManager) serve(method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	rec := httptest.NewRecorder()
	m.DiscordRequestHandler(rec, req)
	return rec
}

// A token Discord refuses costs one invalid request, counted, not two per
// token and more on each route: the rest is answered 401 here.
func TestInvalidTokenCostsOneRequest(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(401)
		w.Write([]byte(`{"message":"401: Unauthorized","code":0}`))
	}))
	defer srv.Close()
	pointAt(t, srv)

	before := invalidRequests.count(time.Now())
	m := NewQueueManager(16, 16)
	for _, path := range []string{"/api/v10/users/@me", "/api/v10/channels/203039963636301824", "/api/v10/users/@me"} {
		if rec := m.serve("GET", path, "Bot revoked"); rec.Code != 401 {
			t.Errorf("%s: status %d", path, rec.Code)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d requests reached Discord, want 1", calls.Load())
	}
	if got := invalidRequests.count(time.Now()) - before; got != 1 {
		t.Errorf("%d invalid requests counted, want 1", got)
	}
}

// Identifying one bot, however long Discord takes, stops no other.
func TestIdentifyingABotBlocksNoOther(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bot slow" {
			<-release
		}
		w.Write([]byte(`{"id":"203039963636301824","username":"x","discriminator":"0"}`))
	}))
	defer srv.Close()
	pointAt(t, srv)

	m := NewQueueManager(16, 16)
	m.serve("GET", "/api/v10/users/@me", "Bot known")
	slow := make(chan struct{})
	go func() { defer close(slow); m.serve("GET", "/api/v10/users/@me", "Bot slow") }()
	defer func() { close(release); <-slow }()
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.serve("GET", "/api/v10/users/@me", "Bot known")
		m.serve("GET", "/api/v10/users/@me", "Bot new")
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("other bots wait for one's identification")
	}
}

// A Discord that fails to identify a bot does not stop its requests: the
// token itself names the bot.
func TestBotIsIdentifiedByItsTokenWhenDiscordFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v9/users/@me" {
			w.WriteHeader(503)
			w.Write([]byte("<html>unavailable</html>"))
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	pointAt(t, srv)
	// "203039963636301824" in base64, then two parts that are not a secret.
	const token = "Bot MjAzMDM5OTYzNjM2MzAxODI0.x.x"
	m := NewQueueManager(16, 16)
	if rec := m.serve("GET", "/api/v10/channels/203039963636301824", token); rec.Code != 204 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if got := m.queues[token].user.Id; got != "203039963636301824" {
		t.Errorf("bot id %q", got)
	}
}

// A 401 locks a token for a while, not until the proxy restarts: Discord
// answers one by mistake now and then.
func TestTokenLockEnds(t *testing.T) {
	until := new(int64)
	lockToken(until)
	if !tokenLocked(until) {
		t.Fatal("not locked")
	}
	*until -= int64(tokenLockFor)
	if tokenLocked(until) {
		t.Error("still locked once its time is up")
	}
	var r refusedTokens
	now := time.Now()
	r.add("Bot a", now)
	r.add("Bot b", now.Add(tokenLockFor))
	if len(r.until) != 1 || !r.has("Bot b", now.Add(tokenLockFor)) {
		t.Errorf("refused tokens kept: %v", len(r.until))
	}
}
