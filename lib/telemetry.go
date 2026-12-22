package lib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sirupsen/logrus"
)

// The telemetry mode forwards every request to the proxy in place and says
// what nirn would have done with it. docs/TELEMETRY.md describes it.

const (
	proxySentHeader   = "X-Proxy-Sent"
	proxyWaitHeader   = "X-Proxy-Wait-Ms"
	proxyReasonHeader = "X-Proxy-Reason"
)

const (
	// telemetryBacklog is how many events may wait for the prediction.
	telemetryBacklog = 8192
	// telemetryPeek bounds what is read of a channel edit before it leaves,
	// and what is kept of an answer to read a refusal in.
	telemetryPeek = 64 << 10
	// liftTolerance is how short of the end of a refusal nirn may send: the
	// answer took some time to come back.
	liftTolerance = 100 * time.Millisecond
)

// telemetryMetrics are made with the telemetry mode, not with the package: off,
// it leaves nothing behind in the proxy's own.
type telemetryMetrics struct {
	requests, decisions, discord429, unattributed, refused, predictorErrors *prometheus.CounterVec
	unneeded, wait                                                          *prometheus.HistogramVec
	latency                                                                 prometheus.Histogram
	upstreamErrors                                                          prometheus.Counter
}

func newTelemetryMetrics(registerer prometheus.Registerer) *telemetryMetrics {
	reg := promauto.With(registerer)
	return &telemetryMetrics{
		requests: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_requests",
			Help: "Requests compared: full when the upstream said what it did, inferred when its answer shows it, degraded otherwise",
		}, []string{"route", "method", "detail"}),
		decisions: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_decisions",
			Help: "What nirn would have done: send, hold or refuse, and why",
		}, []string{"route", "method", "action", "reason"}),
		discord429: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_discord_429",
			Help: "429s from Discord, avoided by nirn or missed",
		}, []string{"route", "method", "scope", "nirn"}),
		unattributed: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_unattributed_429",
			Help: "429s that may come from Discord or from the upstream, by what nirn would have done",
		}, []string{"route", "method", "nirn"}),
		refused: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_upstream_refused",
			Help: "Requests the upstream refused by itself, by what nirn would have done",
		}, []string{"route", "method", "reason", "nirn"}),
		unneeded: reg.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "nirn_telemetry_unneeded_hold_seconds",
			Help:    "How much longer nirn would have held a request Discord accepted, at least that when detail is not full",
			Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 15, 60, 600},
		}, []string{"reason", "detail"}),
		wait: reg.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "nirn_telemetry_wait_seconds",
			Help:    "How long requests would have been held by nirn (predicted) and were by the upstream (actual), or when it does not say, their whole time there (at_most)",
			Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 15, 60, 600},
		}, []string{"side"}),
		latency: reg.NewHistogram(prometheus.HistogramOpts{
			Name:    "nirn_telemetry_added_latency_seconds",
			Help:    "Time nirn itself adds to a request, the network hop excluded",
			Buckets: []float64{.0001, .00025, .0005, .001, .0025, .005, .01, .05, .25},
		}),
		upstreamErrors: reg.NewCounter(prometheus.CounterOpts{
			Name: "nirn_telemetry_upstream_errors",
			Help: "Requests the upstream did not answer, or answered with an error of its own",
		}),
		predictorErrors: reg.NewCounterVec(prometheus.CounterOpts{
			Name: "nirn_telemetry_predictor_errors",
			Help: "Events lost to the prediction: dropped when it lags, panic when it fails",
		}, []string{"kind"}),
	}
}

// Telemetry is the telemetry mode's handler.
type Telemetry struct {
	proxy   *httputil.ReverseProxy
	events  chan *telemetryEvent
	sample  float64
	totals  telemetryTotals
	metrics *telemetryMetrics
	// passesRay says the upstream lets Discord's Cf-Ray through: an answer
	// without one is then its own.
	passesRay atomic.Bool
	// step runs one event of the prediction; tests replace it.
	step func(*model, *telemetryEvent)
}

type telemetryEvent struct {
	o        *observed
	answered bool
	answer   *upstreamAnswer
}

// exchange is what a request carries along the proxy.
type exchange struct {
	o       *observed // nil when it is not observed
	start   time.Time
	left    time.Time
	bodyEnd time.Time
}

type exchangeKey struct{}

// NewTelemetry forwards to the address DISCORD_URL gives. transport carries
// the requests; sample is the share of disagreements to log; the metrics go to
// registerer, or nowhere if it is nil.
func NewTelemetry(transport http.RoundTripper, sample float64, registerer prometheus.Registerer) *Telemetry {
	upstream, _ := url.Parse(discordURL)
	t := &Telemetry{events: make(chan *telemetryEvent, telemetryBacklog), sample: sample, metrics: newTelemetryMetrics(registerer)}
	t.step = func(m *model, e *telemetryEvent) {
		if e.answered {
			e.o.answer = e.answer
			m.answered(e.o)
		} else {
			m.arrive(e.o)
		}
	}
	t.totals.init()
	t.proxy = &httputil.ReverseProxy{
		Transport: passthrough{transport},
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = upstream.Scheme, upstream.Host, ""
			// What Rewrite takes out by default, put back.
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			for _, name := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
				if v, ok := r.In.Header[name]; ok {
					r.Out.Header[name] = v
				}
			}
		},
		ModifyResponse: t.response,
		ErrorHandler:   t.failed,
		BufferPool:     &copyBuffers{},
	}
	go t.predict()
	return t
}

// TelemetryTransport is a transport that changes nothing on the way: answers
// stay compressed as the upstream sent them.
func TelemetryTransport(outboundIP string) http.RoundTripper {
	transport := createTransport(outboundIP, true, discordDialTimeout).(*http.Transport)
	transport.DisableCompression = true
	transport.MaxIdleConnsPerHost = 256
	return transport
}

// copyBuffers lends the buffers bodies are copied through.
type copyBuffers struct{ sync.Pool }

func (p *copyBuffers) Get() []byte {
	if b, ok := p.Pool.Get().(*[]byte); ok {
		return *b
	}
	return make([]byte, 32<<10)
}

func (p *copyBuffers) Put(b []byte) { p.Pool.Put(&b) }

type passthrough struct{ http.RoundTripper }

func (p passthrough) RoundTrip(req *http.Request) (*http.Response, error) {
	if x, ok := req.Context().Value(exchangeKey{}).(*exchange); ok {
		x.left = time.Now()
	}
	return p.RoundTripper.RoundTrip(req)
}

// Handler serves the telemetry mode in place of the proxy's own routes. Not a
// ServeMux: it answers a path with a double slash itself, with a redirect the
// proxy in place would never have sent.
func (t *Telemetry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/nirn/healthz":
			w.WriteHeader(200)
		case "/nirn/telemetry":
			w.Header().Set("content-type", "text/plain; charset=utf-8")
			io.WriteString(w, t.totals.String())
		default:
			t.ServeHTTP(w, r)
		}
	})
}

func (t *Telemetry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	x := &exchange{start: time.Now()}
	t.guard(func() { x.o = t.arrived(r, x.start) })
	t.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), exchangeKey{}, x)))
	if !x.left.IsZero() && !x.bodyEnd.IsZero() {
		t.metrics.latency.Observe((x.left.Sub(x.start) + time.Since(x.bodyEnd)).Seconds())
	}
}

// guard keeps what the prediction does wrong away from the request.
func (t *Telemetry) guard(f func()) {
	defer func() {
		if r := recover(); r != nil {
			t.metrics.predictorErrors.WithLabelValues("panic").Inc()
			t.totals.panics.Add(1)
			logger.WithField("function", "telemetry").Error("prediction failed: ", r)
		}
	}()
	f()
}

func (t *Telemetry) publish(e *telemetryEvent) bool {
	select {
	case t.events <- e:
		return true
	default:
		t.metrics.predictorErrors.WithLabelValues("dropped").Inc()
		t.totals.dropped.Add(1)
		return false
	}
}

// publishAnswer passes on the answer to a request the prediction knows of, or
// tells it that there will be none.
func (t *Telemetry) publishAnswer(o *observed, a *upstreamAnswer) {
	if !t.publish(&telemetryEvent{o: o, answered: true, answer: a}) {
		o.lost.Store(true)
	}
}

func (t *Telemetry) arrived(r *http.Request, at time.Time) *observed {
	path := GetOptimisticBucketPath(r.URL.Path, r.Method)
	if r.ContentLength > 0 && r.ContentLength <= telemetryPeek {
		path = sublimitPath(r, path)
	}
	path = interactionQueuePath(r, path)
	light := &http.Request{Method: r.Method, URL: r.URL}
	o := &observed{at: at, req: light, token: r.Header.Get("Authorization"), path: path, route: routeTemplate(light)}
	var badReserve, badWait error
	o.reserve, badReserve = parseReserve(r.Header)
	o.maxWait, badWait = parseMaxWait(r.Header)
	o.badValue = badReserve != nil || badWait != nil
	if !t.publish(&telemetryEvent{o: o}) {
		return nil
	}
	return o
}

func parseReport(h http.Header) upstreamReport {
	var r upstreamReport
	switch strings.ToLower(h.Get(proxySentHeader)) {
	case "true":
		r.known, r.sent = true, true
	case "false":
		r.known = true
	}
	if ms, err := strconv.ParseFloat(h.Get(proxyWaitHeader), 64); err == nil && ms >= 0 && ms < math.MaxInt32 {
		r.waited, r.wait = true, time.Duration(ms*float64(time.Millisecond))
	}
	switch reason := strings.ToLower(h.Get(proxyReasonHeader)); reason {
	case reasonGlobal, reasonRoute, reasonSublimit, reasonShared, reasonQueue:
		r.reason = reason
	case "":
		r.reason = reasonNone
	default:
		r.reason = "other"
	}
	return r
}

// deduce works out who answered from the answer itself, when the upstream does
// not say. nirn-proxy, in any version, marks the 429s it makes with
// Generated-By-Proxy and passes on Discord's headers; every answer of Discord
// has a Cf-Ray. Nothing in an answer says how long the request had waited.
func (t *Telemetry) deduce(r *upstreamReport, status int, h http.Header) {
	if r.known {
		return
	}
	ray := h.Get("Cf-Ray") != ""
	if ray && !t.passesRay.Load() {
		t.passesRay.Store(true)
	}
	marked := h.Get("Generated-By-Proxy") == "true"
	if !marked && (ray || hasRateLimitHeaders(h)) {
		r.known, r.inferred, r.sent = true, true, true
		return
	}
	if !marked && !t.passesRay.Load() {
		return
	}
	switch status {
	case 401:
		r.reason = reasonToken
	case 404:
		r.reason = reasonWebhook
	case 429:
		r.reason = "unknown"
	default:
		// An error of the upstream's: Discord may have had the request.
		r.failed = true
		return
	}
	r.known, r.inferred = true, true
}

// response sees an answer before its client does, takes the upstream's report
// out of it, and passes it on to the prediction.
func (t *Telemetry) response(resp *http.Response) error {
	x, _ := resp.Request.Context().Value(exchangeKey{}).(*exchange)
	a := &upstreamAnswer{at: time.Now(), status: resp.StatusCode, report: parseReport(resp.Header)}
	t.deduce(&a.report, a.status, resp.Header)
	for _, name := range []string{proxySentHeader, proxyWaitHeader, proxyReasonHeader} {
		resp.Header.Del(name)
	}
	if x == nil || resp.StatusCode == http.StatusSwitchingProtocols {
		if x != nil && x.o != nil {
			x.o.lost.Store(true)
		}
		return nil
	}
	a.header = resp.Header.Clone()
	body := &watchedBody{ReadCloser: resp.Body, ended: func() { x.bodyEnd = time.Now() }}
	resp.Body = body
	if x.o == nil {
		return nil
	}
	send := func() { t.publishAnswer(x.o, a) }
	a.resp = &http.Response{StatusCode: a.status, Header: a.header}
	if a.status != 429 && a.status != 404 {
		send()
		return nil
	}
	// How long a refusal lasts is in its body: seen as it goes by.
	body.keep = &bytes.Buffer{}
	ended := body.ended
	body.ended = func() {
		ended()
		a.resp.Body = io.NopCloser(body.keep)
		send()
	}
	return nil
}

// watchedBody tells when a body is over, and keeps the start of it if asked.
type watchedBody struct {
	io.ReadCloser
	keep  *bytes.Buffer
	ended func()
	once  sync.Once
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.keep != nil && n > 0 {
		b.keep.Write(p[:min(n, telemetryPeek-min(telemetryPeek, b.keep.Len()))])
	}
	if err != nil {
		b.once.Do(b.ended)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	b.once.Do(b.ended)
	return b.ReadCloser.Close()
}

// failed answers for an upstream that did not.
func (t *Telemetry) failed(w http.ResponseWriter, r *http.Request, err error) {
	if x, ok := r.Context().Value(exchangeKey{}).(*exchange); ok && x.o != nil {
		t.publishAnswer(x.o, &upstreamAnswer{at: time.Now(), failed: true})
	}
	if errors.Is(err, context.Canceled) {
		return // the client left
	}
	t.metrics.upstreamErrors.Inc()
	t.totals.upstreamErrors.Add(1)
	logger.WithField("function", "telemetry").Error("upstream did not answer: ", redactURLError(err, r.URL.Path))
	w.Header().Set("content-type", "application/json")
	w.Header().Set("generated-by-proxy", "true")
	w.WriteHeader(http.StatusBadGateway)
	io.WriteString(w, `{"message": "The upstream proxy did not answer.", "code": 0}`)
}

// predict runs the prediction. After a panic it starts over: what it knew may
// be what broke it.
func (t *Telemetry) predict() {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	m := newModel(t.settled)
	swept := time.Now()
	run := func(f func()) {
		before := t.totals.panics.Load()
		t.guard(f)
		if t.totals.panics.Load() != before {
			m = newModel(t.settled)
		}
	}
	for {
		select {
		case e := <-t.events:
			if e.o.model == nil {
				e.o.model = m
			}
			if e.o.model != m {
				continue // of a prediction given up
			}
			run(func() { t.step(m, e) })
		case now := <-ticker.C:
			run(func() {
				m.tick(now)
				if now.Sub(swept) > time.Minute {
					swept = now
					m.sweep(now)
				}
			})
		}
	}
}

// settled counts a request once nirn's decision and the upstream's are known.
func (t *Telemetry) settled(o *observed) {
	a, tot := o.answer, &t.totals
	if a.failed {
		return
	}
	route, method := o.route, methodLabel(o.req.Method)
	action, reason, waited := o.action(), o.reason, o.waited()
	if action == "send" {
		reason = reasonNone
	}
	detail := "full"
	switch {
	case !a.report.known:
		detail = "degraded"
	case a.report.inferred:
		detail = "inferred"
	}
	// What the upstream's wait is known to be within, when it does not say.
	atMost := a.report.wait
	if !a.report.waited {
		atMost = a.at.Sub(o.at)
	}
	t.metrics.requests.WithLabelValues(route, method, detail).Inc()
	t.metrics.decisions.WithLabelValues(route, method, action, reason).Inc()
	if !o.refused {
		t.metrics.wait.WithLabelValues("predicted").Observe(waited.Seconds())
	}
	if a.report.waited {
		t.metrics.wait.WithLabelValues("actual").Observe(a.report.wait.Seconds())
	} else {
		t.metrics.wait.WithLabelValues("at_most").Observe(atMost.Seconds())
	}

	tot.mu.Lock()
	defer tot.mu.Unlock()
	tot.requests[detail]++
	tot.actions[action]++
	times := &tot.reported
	if !a.report.waited {
		times = &tot.unreported
	}
	times.upstream += atMost
	if !o.refused {
		times.predicted += waited
	}

	outcome, upstream := "", ""
	switch {
	case a.report.known && !a.report.sent:
		upstream = "refused"
		t.metrics.refused.WithLabelValues(route, method, a.report.reason, action).Inc()
		tot.refused[action]++
		if action != "refuse" {
			outcome = "nirn would " + action
		}
	case a.status == 429:
		upstream = "429"
		nirn := "missed"
		if o.swapped || o.avoided() {
			nirn = "avoided"
		}
		if a.report.known {
			t.metrics.discord429.WithLabelValues(route, method, scopeLabel(a.header), nirn).Inc()
			tot.discord429[nirn]++
		} else {
			upstream = "429 of unknown origin"
			t.metrics.unattributed.WithLabelValues(route, method, nirn).Inc()
			tot.unattributed[nirn]++
		}
		outcome = nirn
	case a.report.failed:
		t.metrics.upstreamErrors.Inc()
		tot.upstreamErrors.Add(1)
	default:
		upstream = "sent"
		if o.refused {
			if a.status != 401 && a.status != 404 {
				outcome = "nirn would refuse"
			}
			break
		}
		if extra := waited - atMost; extra >= holdFrom && !o.swapped {
			t.metrics.unneeded.WithLabelValues(reason, detail).Observe(extra.Seconds())
			tot.unneeded++
			tot.unneededFor += extra
			outcome = "nirn would hold"
		}
	}
	if outcome == "" {
		return
	}
	tot.routes[method+" "+route+": upstream "+upstream+", "+outcome]++
	if t.sample > 0 && rand.Float64() < t.sample {
		logger.WithFields(logrus.Fields{
			"route": route, "method": method, "status": a.status, "upstream": upstream, "outcome": outcome,
			"nirn": action, "nirnReason": reason, "nirnWaitMs": waited.Milliseconds(),
			"upstreamWaitMs": atMost.Milliseconds(), "upstreamWaitKnown": a.report.waited, "upstreamReason": a.report.reason, "detail": detail,
		}).Info("Telemetry disagreement")
	}
}

func scopeLabel(h http.Header) string {
	switch scope := h.Get("X-RateLimit-Scope"); scope {
	case "user", "global", "shared":
		return scope
	}
	if h.Get("X-RateLimit-Global") == "true" {
		return "global"
	}
	return "unknown"
}

// methodLabel keeps what a client may write there from naming a series.
func methodLabel(method string) string {
	switch method {
	case "GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS":
		return method
	}
	return "other"
}

// telemetryTotals is what the summary says.
type telemetryTotals struct {
	panics, dropped, upstreamErrors atomic.Int64

	mu           sync.Mutex
	since        time.Time
	requests     map[string]int64
	actions      map[string]int64
	discord429   map[string]int64
	unattributed map[string]int64
	refused      map[string]int64
	unneeded     int64
	unneededFor  time.Duration
	// reported covers the requests whose wait the upstream told, unreported
	// the others: Discord's time is then in the upstream's.
	reported, unreported struct{ predicted, upstream time.Duration }
	routes               map[string]int64
}

func (s *telemetryTotals) init() {
	s.since = time.Now()
	s.requests = map[string]int64{}
	s.actions, s.discord429, s.unattributed = map[string]int64{}, map[string]int64{}, map[string]int64{}
	s.refused, s.routes = map[string]int64{}, map[string]int64{}
}

func (s *telemetryTotals) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	round := func(d time.Duration) time.Duration { return d.Round(time.Millisecond) }
	var b strings.Builder
	line := func(name, format string, args ...any) {
		fmt.Fprintf(&b, "%-28s "+format+"\n", append([]any{name}, args...)...)
	}
	fmt.Fprintf(&b, "nirn telemetry over %v (an estimate, see docs/TELEMETRY.md)\n", time.Since(s.since).Round(time.Second))
	line("requests", "%d compared in full, %d inferred, %d degraded", s.requests["full"], s.requests["inferred"], s.requests["degraded"])
	line("nirn would have", "sent %d, held %d, refused %d", s.actions["send"], s.actions["hold"], s.actions["refuse"])
	line("429 from Discord", "%d avoided by nirn, %d missed", s.discord429["avoided"], s.discord429["missed"])
	line("429 of unknown origin", "%d avoided by nirn, %d missed", s.unattributed["avoided"], s.unattributed["missed"])
	line("refused by the upstream", "nirn would have sent %d, held %d, refused %d", s.refused["send"], s.refused["hold"], s.refused["refuse"])
	line("held by nirn for nothing", "%d, %v at least in all", s.unneeded, round(s.unneededFor))
	line("wait in all", "%v predicted, %v actual", round(s.reported.predicted), round(s.reported.upstream))
	line("wait the upstream hides", "%v predicted, at most %v, Discord's time included", round(s.unreported.predicted), round(s.unreported.upstream))
	line("upstream failed", "%d", s.upstreamErrors.Load())
	line("prediction", "%d panics, %d events dropped", s.panics.Load(), s.dropped.Load())

	names := make([]string, 0, len(s.routes))
	for name := range s.routes {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if s.routes[names[i]] != s.routes[names[j]] {
			return s.routes[names[i]] > s.routes[names[j]]
		}
		return names[i] < names[j]
	})
	for i, name := range names {
		if i == 0 {
			b.WriteString("most frequent disagreements\n")
		}
		if i == 10 {
			break
		}
		fmt.Fprintf(&b, "%8d  %s\n", s.routes[name], name)
	}
	return b.String()
}

// LogSummaries writes the summary to the log every interval.
func (t *Telemetry) LogSummaries(every time.Duration) {
	for range time.Tick(every) {
		logger.Info("Telemetry summary\n" + t.totals.String())
	}
}
