package lib

import (
	"bytes"
	"compress/gzip"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

// telemetryOver serves the telemetry mode in front of an upstream.
func telemetryOver(t *testing.T, upstream http.Handler) (string, *Telemetry) {
	t.Helper()
	srv := httptest.NewServer(upstream)
	t.Cleanup(srv.Close)
	pointAt(t, srv)
	tel := NewTelemetry(TelemetryTransport(""), 1, nil)
	front := httptest.NewServer(tel.Handler())
	t.Cleanup(front.Close)
	return front.URL, tel
}

// What the upstream receives and what the client gets back are what each
// would have had without nirn, but for the upstream's report.
func TestTelemetryChangesNothingOnTheWay(t *testing.T) {
	var got *http.Request
	var gotBody []byte
	var squeezed bytes.Buffer
	z := gzip.NewWriter(&squeezed)
	io.WriteString(z, `{"message":"no","code":50013}`)
	z.Close()
	url, _ := telemetryOver(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		gotBody, _ = io.ReadAll(r.Body)
		h := w.Header()
		h.Set("X-RateLimit-Bucket", "b")
		h.Set("Content-Encoding", "gzip")
		h.Set("X-Proxy-Sent", "true")
		h.Set("X-Proxy-Wait-Ms", "12")
		h.Set("X-Proxy-Reason", "route")
		h.Add("Set-Cookie", "a=1")
		h.Add("Set-Cookie", "b=2")
		w.WriteHeader(403)
		w.Write(squeezed.Bytes())
	}))
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	form.WriteField("payload_json", `{"content":"hi"}`)
	file, _ := form.CreateFormFile("files[0]", "a.bin")
	file.Write(bytes.Repeat([]byte{0, 1, 2}, 1<<20))
	form.Close()
	sent := body.Bytes()
	const path = "/api/v9/channels/203039963636301824/messages/203039963636301824/reactions/%23%EF%B8%8F%E2%83%A3/@me?a=1;b&c=%20"
	req, _ := http.NewRequest("PUT", url+path, bytes.NewReader(sent))
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bot secret")
	req.Header.Set("X-Audit-Log-Reason", "caf%C3%A9")
	req.Header.Set("X-Forwarded-For", "10.0.0.1")
	req.Header.Set("X-RateLimit-Reserve", "30")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := io.ReadAll(resp.Body)

	if got.RequestURI != path || got.Method != "PUT" || got.ContentLength != int64(len(sent)) || !bytes.Equal(gotBody, sent) {
		t.Errorf("upstream received %s %s, %d bytes", got.Method, got.RequestURI, len(gotBody))
	}
	for name, values := range req.Header {
		if strings.Join(got.Header[name], "|") != strings.Join(values, "|") {
			t.Errorf("%s reached the upstream as %q", name, got.Header[name])
		}
	}
	if resp.StatusCode != 403 || !bytes.Equal(answer, squeezed.Bytes()) || len(resp.Header["Set-Cookie"]) != 2 || resp.Header.Get("X-RateLimit-Bucket") != "b" {
		t.Errorf("client received %d %v", resp.StatusCode, resp.Header)
	}
	for name := range resp.Header {
		if strings.HasPrefix(name, "X-Proxy-") {
			t.Errorf("%s reached the client", name)
		}
	}
}

func TestTelemetrySurvivesItsPrediction(t *testing.T) {
	url, tel := telemetryOver(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	var stuck atomic.Bool
	block := make(chan struct{})
	defer close(block)
	tel.step = func(*model, *telemetryEvent) {
		if stuck.Load() {
			<-block
			return
		}
		panic("broken")
	}
	for i := 0; i < 20; i++ {
		if resp, err := http.Get(url + telemetryRoute); err != nil || resp.StatusCode != 204 {
			t.Fatalf("request %d: %v %v", i, resp, err)
		}
	}
	stuck.Store(true)
	for i := 0; i < telemetryBacklog+10; i++ {
		tel.publish(&telemetryEvent{o: &observed{}})
	}
	if resp, err := http.Get(url + telemetryRoute); err != nil || resp.StatusCode != 204 {
		t.Fatalf("with a stuck prediction: %v %v", resp, err)
	}
	if tel.totals.panics.Load() == 0 || tel.totals.dropped.Load() == 0 {
		t.Errorf("%d panics and %d drops counted", tel.totals.panics.Load(), tel.totals.dropped.Load())
	}
}

func TestTelemetryAnswersForAnUpstreamThatIsDown(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	pointAt(t, srv)
	front := httptest.NewServer(NewTelemetry(TelemetryTransport(""), 0, nil).Handler())
	defer front.Close()
	srv.Close()
	resp, err := http.Post(front.URL+telemetryRoute, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 502 || resp.Header.Get("Generated-By-Proxy") != "true" || !strings.Contains(string(body), `"message"`) {
		t.Errorf("%d %v %s", resp.StatusCode, resp.Header, body)
	}
}

// End to end: a second request sent into an announced empty bucket is refused
// by Discord, and counted as one nirn avoids. No label carries an id or a
// token.
func TestTelemetryCountsWhatNirnAvoids(t *testing.T) {
	calls := 0
	url, tel := telemetryOver(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		h := w.Header()
		h.Set("X-Proxy-Sent", "true")
		h.Set("X-RateLimit-Limit", "1")
		h.Set("X-RateLimit-Remaining", "0")
		h.Set("X-RateLimit-Reset-After", "0.3")
		h.Set("X-RateLimit-Bucket", "telemetry-avoid")
		h.Set("X-RateLimit-Scope", "user")
		if calls == 2 {
			w.WriteHeader(429)
			io.WriteString(w, `{"retry_after":0.25}`)
		}
	}))
	const route = "/channels/{channel_id}/typing"
	counter := tel.metrics.discord429.WithLabelValues(route, "POST", "user", "avoided")
	before := testutil.ToFloat64(counter)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("POST", url+"/api/v10/channels/203039963636301824/typing", nil)
		req.Header.Set("Authorization", "Bot secret-token")
		http.DefaultClient.Do(req)
	}
	deadline := time.Now().Add(3 * time.Second)
	for testutil.ToFloat64(counter) == before && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := testutil.ToFloat64(counter) - before; got != 1 {
		t.Errorf("%v avoided, want 1\n%s", got, tel.totals.String())
	}
	resp, _ := http.Get(url + "/nirn/telemetry")
	summary, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(summary), "1 avoided by nirn, 0 missed") || strings.Contains(string(summary), "secret") || strings.Contains(string(summary), "203039963636301824") {
		t.Errorf("summary:\n%s", summary)
	}
}

// A proxy that says nothing of what it does, and drops Discord's headers,
// leaves the origin of its 429s unknown: they are not counted as Discord's.
func TestTelemetryWithASilentUpstream(t *testing.T) {
	url, tel := telemetryOver(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1.5")
		w.WriteHeader(429)
	}))
	http.Get(url + telemetryRoute)
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(tel.totals.String(), "0 compared in full, 0 inferred, 1 degraded") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := tel.totals.String(); !strings.Contains(got, "429 of unknown origin        0 avoided by nirn, 1 missed") {
		t.Errorf("summary:\n%s", got)
	}
}

// Paths a router would tidy up with a redirect go through as they are.
func TestTelemetryDoesNotTidyPaths(t *testing.T) {
	var got string
	url, _ := telemetryOver(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Method + " " + r.RequestURI }))
	for _, path := range []string{"/api/v10//channels/1/messages", "/api/v10/channels/../users/@me", "//api/v10/gateway", "/nirn/healthz/"} {
		got = ""
		req, _ := http.NewRequest("POST", url+path, strings.NewReader("{}"))
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 200 || got != "POST "+path {
			t.Errorf("%s: status %d, upstream received %q", path, resp.StatusCode, got)
		}
	}
}

// An answer the prediction had no room for does not leave its request, and
// those behind it, waiting for good.
func TestTelemetryGetsOverALostAnswer(t *testing.T) {
	s := newScript()
	lost := s.arrive(0, "POST", telemetryRoute, "Bot a")
	tel := &Telemetry{events: make(chan *telemetryEvent), metrics: newTelemetryMetrics(nil)} // full
	tel.publishAnswer(lost, &upstreamAnswer{at: s.at(50)})
	next := s.arrive(1000, "POST", telemetryRoute, "Bot a")
	s.answer(1100, next, 200, bucket(5, 4, "5"), "")
	s.m.tick(s.at(2000))
	if !s.done[next] || s.done[lost] {
		t.Errorf("next settled: %v, lost settled: %v", s.done[next], s.done[lost])
	}
	s.m.sweep(s.at(3_600_000))
	if len(s.m.queues) != 0 {
		t.Error("the queue of a lost answer is never forgotten")
	}
}

// An unmodified nirn-proxy in place says nothing of what it does: who answered
// is read from its answer, and what cannot be is not made up.
func TestTelemetryReadsAnotherNirn(t *testing.T) {
	discord := map[string]string{"Cf-Ray": "1-CDG"}
	limits := map[string]string{"X-RateLimit-Scope": "user", "X-RateLimit-Bucket": "b"}
	own := map[string]string{"Generated-By-Proxy": "true", "X-RateLimit-Scope": "user"}
	const refused, sent, failed, unknown = "refused", "sent", "failed", "unknown"
	for _, c := range []struct {
		name      string
		passesRay bool // an earlier answer had a Cf-Ray
		status    int
		header    map[string]string
		want      string
	}{
		{"accepted by Discord", false, 200, discord, sent},
		{"refused by Discord", false, 429, limits, sent},
		{"refused by Cloudflare", false, 429, discord, sent},
		{"a 429 of nirn's", false, 429, own, refused},
		{"a 401 of nirn's", true, 401, nil, refused},
		{"a 401 of Discord's", true, 401, discord, sent},
		{"a webhook nirn remembers", true, 404, nil, refused},
		{"a timeout of nirn's", true, 408, nil, failed},
		{"an error of nirn's", true, 500, nil, failed},
		{"an error of Discord's", true, 500, discord, sent},
		{"a 401 of anyone's", false, 401, nil, unknown},
		{"a 204 of anyone's", false, 204, nil, unknown},
	} {
		tel := &Telemetry{}
		tel.passesRay.Store(c.passesRay)
		h := http.Header{}
		for k, v := range c.header {
			h.Set(k, v)
		}
		r := parseReport(h)
		tel.deduce(&r, c.status, h)
		got := unknown
		switch {
		case r.failed:
			got = failed
		case r.known && r.sent:
			got = sent
		case r.known:
			got = refused
		}
		if got != c.want || r.known && !r.inferred || r.waited {
			t.Errorf("%s: %+v, want %s", c.name, r, c.want)
		}
	}

	// What the upstream says itself comes first.
	r := upstreamReport{known: true}
	(&Telemetry{}).deduce(&r, 200, http.Header{"Cf-Ray": {"1"}})
	if r.sent || r.inferred {
		t.Errorf("a report was overruled: %+v", r)
	}
}

// Held as long by the proxy in place, whose wait is not known, a request is not
// one nirn would hold for nothing: its whole time there may have been a wait.
func TestTelemetryDoesNotGuessAWait(t *testing.T) {
	tel := &Telemetry{metrics: newTelemetryMetrics(nil)}
	tel.totals.init()
	now := time.Now()
	settle := func(held, took time.Duration, known bool) {
		tel.settled(&observed{at: now, req: httptest.NewRequest("GET", "/", nil), send: now.Add(held), reason: reasonRoute,
			answer: &upstreamAnswer{at: now.Add(took), status: 200, header: http.Header{}, report: upstreamReport{known: true, sent: true, inferred: !known, waited: known}}})
	}
	settle(5*time.Second, 5100*time.Millisecond, false)
	if tel.totals.unneeded != 0 {
		t.Errorf("a wait that may be the same counts as one for nothing")
	}
	settle(5*time.Second, 2*time.Second, false)
	if tel.totals.unneeded != 1 || tel.totals.unneededFor != 3*time.Second {
		t.Errorf("%d for nothing, %v, want 1 and 3s", tel.totals.unneeded, tel.totals.unneededFor)
	}
	settle(time.Second, 2*time.Second, true)
	if got := tel.totals.String(); !strings.Contains(got, "1s predicted, 0s actual") || !strings.Contains(got, "10s predicted, at most 7.1s") {
		t.Errorf("known and unknown waits are mixed:\n%s", got)
	}
}
