package lib

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const webhookPath = "/api/v10/webhooks/203039963636301824/x"

// frontOf serves a proxy in front of a fake Discord.
func frontOf(t *testing.T, discord http.HandlerFunc) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/users/@me") {
			io.WriteString(w, `{"id":"203039963636301824","username":"a","discriminator":"0"}`)
			return
		}
		discord(w, r)
	}))
	t.Cleanup(srv.Close)
	pointAt(t, srv)
	front := httptest.NewServer(NewQueueManager(16, 16).CreateMux())
	t.Cleanup(front.Close)
	return front
}

// A request whose client leaves while it waits never reaches Discord, with a
// body too: net/http only sees the client leave once the body is read.
func TestAbandonedRequestWithABodyIsNotSent(t *testing.T) {
	for _, reserve := range []string{"", "50"} {
		var sent atomic.Int64
		front := frontOf(t, func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			sent.Add(1)
			w.Header().Set("X-RateLimit-Limit", "5")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset-After", "0.300")
		})
		post := func(ctx context.Context) {
			req, _ := http.NewRequestWithContext(ctx, "POST", front.URL+"/api/v10/channels/203039963636301824/messages", strings.NewReader(`{"content":"x"}`))
			req.Header.Set("Authorization", "Bot abandoned"+reserve)
			req.Header.Set(reserveHeader, reserve)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}
		post(context.Background())
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		post(ctx)
		cancel()
		time.Sleep(time.Second)
		if n := sent.Load(); n != 1 {
			t.Errorf("reserve %q: %d requests reached Discord, want 1", reserve, n)
		}
	}
}

// A webhook's own token being refused says nothing of the bot's.
func TestRefusedWebhookTokenDoesNotLockTheBot(t *testing.T) {
	front := frontOf(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/webhooks/") {
			w.WriteHeader(401)
		}
	})
	for path, want := range map[string]int{webhookPath: 401, "/api/v10/guilds/203039963636301824": 200} {
		for range 2 {
			req, _ := http.NewRequest("GET", front.URL+path, nil)
			req.Header.Set("Authorization", "Bot webhook")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != want || resp.Header.Get("generated-by-proxy") != "" {
				t.Errorf("%s: status %d, by the proxy: %q", path, resp.StatusCode, resp.Header.Get("generated-by-proxy"))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// Ordinary traffic that never stops does not keep a held request from its
// answer.
func TestMaxWaitHoldsUnderSteadyTraffic(t *testing.T) {
	q := newTestQueue(&fakeDiscord{answer: func(*http.Request, []byte) (int, http.Header, string) {
		time.Sleep(5 * time.Millisecond)
		h := http.Header{}
		h.Set("X-RateLimit-Limit", "1000")
		h.Set("X-RateLimit-Remaining", "999")
		h.Set("X-RateLimit-Reset-After", "0.001")
		return 200, h, ""
	}})
	stop := time.Now().Add(1500 * time.Millisecond)
	var all sync.WaitGroup
	for range 4 {
		all.Add(1)
		go func() {
			defer all.Done()
			for time.Now().Before(stop) {
				q.send(t, "GET", reserveRoute, "")
			}
		}()
	}
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	done, _ := q.queueHeld(context.Background(), reserveRoute, "10", "0.3")
	<-done
	if took := time.Since(start); took > 600*time.Millisecond {
		t.Errorf("answered after %v, want its max wait of 300ms", took)
	}
	all.Wait()
}

// The limits an answer announces hold even if its body never comes.
func TestLimitsOfACutAnswerCount(t *testing.T) {
	var mu sync.Mutex
	var at []time.Time
	front := frontOf(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		at = append(at, time.Now())
		first := len(at) == 1
		mu.Unlock()
		w.Header().Set("X-RateLimit-Limit", "1")
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset-After", "0.800")
		io.WriteString(w, "{")
		w.(http.Flusher).Flush()
		if first {
			<-r.Context().Done()
		}
	})
	old := contextTimeout
	contextTimeout = 200 * time.Millisecond
	defer func() { contextTimeout = old }()
	var status []int
	for range 2 {
		resp, err := http.Get(front.URL + "/api/v10/guilds/203039963636301824/members")
		if err != nil {
			t.Fatal(err)
		}
		status = append(status, resp.StatusCode)
	}
	if status[0] != 408 {
		t.Errorf("status %d for an answer Discord never finished, want 408", status[0])
	}
	if gap := at[1].Sub(at[0]); gap < 800*time.Millisecond {
		t.Errorf("sent %v after the bucket emptied", gap)
	}
}

// Headers about the client's connection stay on it, and a redirect goes back
// to the client.
func TestRequestReachesDiscordAsItCame(t *testing.T) {
	var got *http.Request
	front := frontOf(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		http.Redirect(w, r, "/elsewhere", 302)
	})
	client.CheckRedirect = keepRedirect
	req, _ := http.NewRequest("POST", front.URL+"/"+webhookPath, strings.NewReader("{}"))
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAMAAABkAAQAAP__")
	req.Header.Set("X-Audit-Log-Reason", "kept")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 302 || resp.Header.Get("Location") != "/elsewhere" {
		t.Errorf("status %d to %q, want Discord's redirect", resp.StatusCode, resp.Header.Get("Location"))
	}
	if got.Method != "POST" || got.RequestURI != webhookPath {
		t.Errorf("Discord got %s %s", got.Method, got.RequestURI)
	}
	if got.Header.Get("Upgrade") != "" || got.Header.Get("HTTP2-Settings") != "" || got.Header.Get("X-Audit-Log-Reason") != "kept" {
		t.Errorf("Discord got %v", got.Header)
	}
}

// A burst reuses its connections to Discord.
func TestConnectionsAreReused(t *testing.T) {
	var opened atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(10 * time.Millisecond) }))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			opened.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	c := &http.Client{Transport: createTransport("", true, time.Second)}
	for range 5 {
		var burst sync.WaitGroup
		for range 20 {
			burst.Add(1)
			go func() {
				defer burst.Done()
				if resp, err := c.Get(srv.URL); err == nil {
					io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
			}()
		}
		burst.Wait()
	}
	if n := opened.Load(); n > 40 {
		t.Errorf("%d connections for bursts of 20", n)
	}
}

// Neither HTTP_PROXY nor OUTBOUND_IP applies between nodes.
func TestPeersAreReachedDirectly(t *testing.T) {
	oldClient, oldPeer, oldTimeout, oldDetection := client, peerClient, contextTimeout, disableRestLimitDetection
	defer func() {
		client, peerClient, contextTimeout, disableRestLimitDetection = oldClient, oldPeer, oldTimeout, oldDetection
	}()
	ConfigureDiscordHTTPClient("192.0.2.1", 2*time.Minute, true, "", true)
	if peerClient.Transport.(*http.Transport).Proxy != nil {
		t.Error("requests between nodes go through HTTP_PROXY")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if _, err := peerClient.Get(srv.URL); err != nil {
		t.Error("requests between nodes leave from OUTBOUND_IP:", err)
	}
	if client.Timeout < 2*time.Minute {
		t.Errorf("REQUEST_TIMEOUT cut to %v", client.Timeout)
	}
}

func TestGlobalOverrides(t *testing.T) {
	old := globalOverrideMap
	defer func() { globalOverrideMap = old }()
	globalOverrideMap = map[string]uint{}
	parseGlobalOverrides("203039963636301824:100, 203039963636301825 : 80,")
	if len(globalOverrideMap) != 2 || globalOverrideMap["203039963636301825"] != 80 {
		t.Errorf("read %v", globalOverrideMap)
	}
	for _, bad := range []string{"203039963636301824", "203039963636301824:-1", "203039963636301824:0", "203039963636301824:9999999", "x:50"} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%q accepted", bad)
				}
			}()
			parseGlobalOverrides(bad)
		}()
	}
}

// A request waiting on another node is answered when this one shuts down.
func TestShutdownAnswersRelayedRequests(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer peer.Close()
	m := clusterOf(t, 1)[0]
	m.orderedClusterMembers, m.nameToAddressMap = []string{"p"}, map[string]string{"p": peer.Listener.Addr().String()}
	old := contextTimeout
	contextTimeout = 100 * time.Millisecond
	defer func() { contextTimeout = old }()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		m.CreateMux().ServeHTTP(rec, httptest.NewRequest("GET", "/api/v10/guilds/203039963636301824", nil))
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	m.drain()
	select {
	case <-done:
		if rec.Code != 429 {
			t.Errorf("status %d, want 429", rec.Code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting after the shutdown")
	}
}

// Whatever path clients send, metrics keep a bounded number of routes.
func TestMetricsRoutesAreBounded(t *testing.T) {
	for path, want := range map[string]string{
		"/wp-login.php": "/unknown", "/": "/unknown", "/api/v10/nope/203039963636301824": "/unknown",
		"/api/v10/guilds/templates/hgM48av5Q69A":        "/guilds/templates/!",
		"/api/v10/channels/203039963636301824/messages": "/channels/!/messages",
		"/api/v10/invites/abc":                          "/invites/!",
		"/api/v10/gateway/bot":                          "/gateway/bot",
	} {
		if got := GetMetricsPath(path); got != want {
			t.Errorf("%s gives %s, want %s", path, got, want)
		}
	}
}

// Ordinary requests go before a held one: the prediction lets them.
func TestModelLetsOrdinaryTrafficPassAHeldRequest(t *testing.T) {
	s := newScript()
	s.answer(10, s.arrive(0, "GET", telemetryRoute, "Bot a"), 200, bucket(5, 2, "5"), "")
	s.arriveReserved(20, "GET", telemetryRoute, "Bot a", 50)
	for i := range 2 {
		if o := s.arrive(30+i, "GET", telemetryRoute, "Bot a"); o.waited() > time.Second {
			t.Errorf("ordinary request %d: %s for %v, %s", i, o.action(), o.waited(), o.reason)
		}
	}
}
