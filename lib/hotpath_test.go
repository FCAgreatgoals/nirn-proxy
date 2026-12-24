package lib

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// instantDiscord answers every request at once, with a bucket never short, so
// that what is measured is the proxy alone.
type instantDiscord struct{}

func (instantDiscord) RoundTrip(req *http.Request) (*http.Response, error) {
	h := http.Header{
		"Content-Type":            {"application/json"},
		"X-Ratelimit-Bucket":      {"hotpath"},
		"X-Ratelimit-Limit":       {"1000000"},
		"X-Ratelimit-Remaining":   {"999999"},
		"X-Ratelimit-Reset":       {"1700000000.000"},
		"X-Ratelimit-Reset-After": {"1.000"},
		"Cf-Ray":                  {"0-CDG"},
		"Via":                     {"1.1 google"},
		"Date":                    {"Mon, 01 Jan 2024 00:00:00 GMT"},
	}
	if req.Body != nil {
		io.Copy(io.Discard, req.Body)
	}
	return &http.Response{Status: "200 OK", StatusCode: 200, Header: h, Request: req,
		Body: io.NopCloser(strings.NewReader(`{"id":"1","username":"bot","discriminator":"0"}`))}, nil
}

// blankWriter is a client that costs nothing.
type blankWriter struct {
	header http.Header
	status int
}

func (w *blankWriter) Header() http.Header         { return w.header }
func (w *blankWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *blankWriter) WriteHeader(status int)      { w.status = status }

type hotRequest struct{ name, method, path, body string }

var hotRequests = []hotRequest{
	{"message", "POST", "/api/v10/channels/203039963636301824/messages", `{"content":"hello"}`},
	{"channel", "PATCH", "/api/v10/channels/203039963636301824", `{"rate_limit_per_user":5}`},
	{"ban", "PUT", "/api/v10/guilds/203039963636301824/bans/203039963636301825", `{}`},
	{"callback", "POST", "/api/v10/interactions/203039963636301824/" + strings.Repeat("a", 120) + "/callback", `{"type":5}`},
}

// hotProxy serves requests as main does with the telemetry mode off, and
// returns a function that sends one.
func hotProxy(tb testing.TB) func(hotRequest) {
	tb.Helper()
	oldClient, oldTimeout, oldLimits := client, contextTimeout, globalOverrideMap
	client, contextTimeout, globalOverrideMap = &http.Client{Transport: instantDiscord{}}, time.Minute, map[string]uint{"1": 1_000_000}
	tb.Cleanup(func() { client, contextTimeout, globalOverrideMap = oldClient, oldTimeout, oldLimits })
	handler := NewQueueManager(50, 16).CreateMux()
	return func(r hotRequest) {
		req, _ := http.NewRequest(r.method, r.path, strings.NewReader(r.body))
		req.Header = http.Header{"Authorization": {"Bot MQ.a.b"}, "Content-Type": {"application/json"}, "User-Agent": {"bot"}}
		w := &blankWriter{header: http.Header{}}
		handler.ServeHTTP(w, req)
		if w.status != 200 {
			tb.Errorf("%s: status %d", r.name, w.status)
		}
	}
}

func BenchmarkHotPath(b *testing.B) {
	for _, r := range hotRequests {
		b.Run(r.name, func(b *testing.B) {
			send := hotProxy(b)
			send(r)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				send(r)
			}
		})
	}
}

// The telemetry mode turned on, its network hop left out.
func BenchmarkTelemetry(b *testing.B) {
	r := hotRequests[0]
	handler := NewTelemetry(instantDiscord{}, 0, nil).Handler()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		req, _ := http.NewRequest(r.method, r.path, strings.NewReader(r.body))
		req.Header = http.Header{"Authorization": {"Bot MQ.a.b"}, "Content-Type": {"application/json"}}
		handler.ServeHTTP(&blankWriter{header: http.Header{}}, req)
	}
}
