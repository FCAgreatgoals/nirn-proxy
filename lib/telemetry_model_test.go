package lib

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// script feeds the model events at times of its own and gathers what it
// decided, so that each scenario has one right answer.
type script struct {
	t0   time.Time
	m    *model
	done map[*observed]bool
}

func newScript() *script {
	s := &script{t0: time.Now(), done: map[*observed]bool{}}
	s.m = newModel(func(o *observed) { s.done[o] = true })
	return s
}

func (s *script) at(ms int) time.Time { return s.t0.Add(time.Duration(ms) * time.Millisecond) }

func (s *script) arrive(ms int, method, path, token string) *observed {
	return s.arriveReserved(ms, method, path, token, noReserve)
}

func (s *script) arriveReserved(ms int, method, path, token string, reserve int) *observed {
	req := httptest.NewRequest(method, path, nil)
	o := &observed{at: s.at(ms), req: req, token: token, reserve: reserve, maxWait: 6 * time.Hour, route: routeTemplate(req),
		path: interactionQueuePath(req, GetOptimisticBucketPath(req.URL.Path, method))}
	s.m.arrive(o)
	return o
}

func (s *script) answer(ms int, o *observed, status int, header map[string]string, body string) {
	h := http.Header{}
	for k, v := range header {
		h.Set(k, v)
	}
	o.answer = &upstreamAnswer{at: s.at(ms), status: status, header: h, report: upstreamReport{known: true, sent: true, waited: true},
		resp: &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}}
	s.m.answered(o)
}

func bucket(limit, remaining int, reset string) map[string]string {
	return map[string]string{"X-RateLimit-Limit": strconv.Itoa(limit), "X-RateLimit-Remaining": strconv.Itoa(remaining), "X-RateLimit-Reset-After": reset}
}

func refusal(scope, retry string) (map[string]string, string) {
	h := map[string]string{"X-RateLimit-Scope": scope, "Retry-After": "1"}
	if scope == "global" {
		h["X-RateLimit-Global"] = "true"
	}
	return h, `{"retry_after":` + retry + `}`
}

const telemetryRoute = "/api/v10/channels/203039963636301824/messages"

// Ten requests at once into a bucket of five: the current proxy sent them all
// and five were refused. One at a time, nirn sends five and holds the rest,
// whatever the order the answers come in.
func TestModelHoldsABurstPastItsBucket(t *testing.T) {
	for name, order := range map[string][]int{"in order": {0, 1, 2, 3, 4}, "out of order": {4, 0, 3, 1, 2}} {
		t.Run(name, func(t *testing.T) {
			s := newScript()
			var burst []*observed
			for i := 0; i < 10; i++ {
				burst = append(burst, s.arrive(0, "POST", telemetryRoute, "Bot a"))
			}
			for i, k := range order {
				s.answer(100+i, burst[k], 200, bucket(5, 4-k, "5"), "")
			}
			for _, o := range burst[5:] {
				h, body := refusal("user", "4.900")
				s.answer(106, o, 429, h, body)
			}
			s.m.tick(s.at(120_000))
			for i, o := range burst {
				if !s.done[o] {
					t.Fatalf("request %d never settled", i)
				}
				if i < 5 && o.waited() > time.Second {
					t.Errorf("request %d, within the bucket, held %v", i, o.waited())
				}
				if i >= 5 && !o.avoided() {
					t.Errorf("request %d would be sent after %v, into the refusal", i, o.waited())
				}
			}
		})
	}
}

// Sent side by side, the requests Discord takes are not the first ones: nirn
// would have sent as many, in their order. None is missed, none held in vain.
func TestModelComparesWhateverTheOrder(t *testing.T) {
	s := newScript()
	var burst []*observed
	for i := 0; i < 10; i++ {
		burst = append(burst, s.arrive(0, "POST", telemetryRoute, "Bot a"))
	}
	h, body := refusal("user", "4.900")
	for i := 0; i < 5; i++ {
		s.answer(10, burst[i], 429, h, body)
	}
	for i := 5; i < 10; i++ {
		s.answer(11, burst[i], 200, bucket(5, 9-i, "5"), "")
	}
	s.m.tick(s.at(250))
	s.m.tick(s.at(120_000))
	for i, o := range burst {
		if !s.done[o] || !o.swapped && (i < 5 && !o.avoided() || i >= 5 && o.waited() > time.Second) {
			t.Errorf("request %d: settled %v, swapped %v, %v", i, s.done[o], o.swapped, o.waited())
		}
	}
}

// Sixty requests at once on as many buckets: fifty go in the first second.
func TestModelHoldsPastTheGlobalLimit(t *testing.T) {
	s := newScript()
	var all []*observed
	for i := 0; i < 60; i++ {
		all = append(all, s.arrive(0, "GET", "/api/v10/channels/"+strconv.Itoa(203039963636301824+i), "Bot a"))
	}
	other := s.arrive(0, "GET", telemetryRoute, "Bot b")
	held := 0
	for _, o := range all {
		if o.action() == "hold" {
			held++
			if o.reason != reasonGlobal || o.waited() < time.Second || o.waited() > 1100*time.Millisecond {
				t.Errorf("held %v for %s", o.waited(), o.reason)
			}
		}
	}
	if held != 10 {
		t.Errorf("%d held, want 10", held)
	}
	if other.action() != "send" {
		t.Error("another bot waits for this one's global limit")
	}
}

// A refusal nothing announced is missed; the next request, sent into it, is
// one nirn avoids.
func TestModelLearnsFromARefusal(t *testing.T) {
	s := newScript()
	for _, scope := range []string{"shared", "user", "global"} {
		path := "/api/v10/guilds/203039963636301824/prune"
		first := s.arrive(0, "POST", path, "Bot "+scope)
		h, body := refusal(scope, "60")
		if scope == "global" {
			h["Retry-After"] = "60"
		}
		s.answer(50, first, 429, h, body)
		second := s.arrive(500, "POST", path, "Bot "+scope)
		h, body = refusal(scope, "59.5")
		if scope == "global" {
			h["Retry-After"] = "59"
		}
		s.answer(550, second, 429, h, body)
		s.m.tick(s.at(120_000))
		if first.avoided() {
			t.Errorf("%s: the first refusal could not be foreseen", scope)
		}
		if !second.avoided() {
			t.Errorf("%s: the second request would go after %v", scope, second.waited())
		}
	}
}

// A request the current proxy refused never reached Discord: the bucket is
// left as it was.
func TestModelForgetsWhatWasNeverSent(t *testing.T) {
	s := newScript()
	first := s.arrive(0, "POST", telemetryRoute, "Bot a")
	s.answer(50, first, 200, bucket(5, 1, "5"), "")
	for i := 0; i < 5; i++ {
		o := s.arrive(100+i*200, "POST", telemetryRoute, "Bot a")
		if o.action() != "send" {
			t.Fatalf("try %d: %s for %s", i, o.action(), o.reason)
		}
		o.answer = &upstreamAnswer{at: s.at(101 + i*200), status: 429, header: http.Header{}, report: upstreamReport{known: true}}
		s.m.answered(o)
	}
}

// nirn never sends a request before the one ahead of it is answered, however
// long that takes: of twelve, five go and the seven others wait for the reset,
// as the current proxy says by refusing them.
func TestModelWaitsForTheAnswerBefore(t *testing.T) {
	s := newScript()
	s.m.latency = 5 * time.Millisecond // far below what comes
	var all []*observed
	for i := 0; i < 12; i++ {
		all = append(all, s.arrive(0, "POST", telemetryRoute, "Bot a"))
	}
	for i := 0; i < 5; i++ {
		s.answer(200*(i+1), all[i], 200, bucket(5, 4-i, "5"), "")
	}
	for _, o := range all[5:] {
		o.answer = &upstreamAnswer{at: s.at(1001), status: 429, header: http.Header{}, report: upstreamReport{known: true}}
		s.m.answered(o)
		if o.action() != "hold" || o.waited() < 5*time.Second || o.reason != reasonRoute {
			t.Errorf("%s for %s, %v", o.action(), o.reason, o.waited())
		}
	}
}

// The current proxy may refuse a request before the answer that made it do so
// gets here: the decision waits for it.
func TestModelWaitsForTheReasonOfARefusal(t *testing.T) {
	s := newScript()
	first := s.arrive(0, "POST", telemetryRoute, "Bot a")
	second := s.arrive(1, "POST", telemetryRoute, "Bot a")
	second.answer = &upstreamAnswer{at: s.at(20), status: 429, header: http.Header{}, report: upstreamReport{known: true}}
	s.m.answered(second)
	s.answer(21, first, 200, bucket(5, 0, "5"), "")
	s.m.tick(s.at(500))
	if !s.done[second] || second.action() != "hold" || second.waited() < 5*time.Second {
		t.Errorf("settled %v: %s, %v", s.done[second], second.action(), second.waited())
	}
	next := s.arrive(6000, "POST", telemetryRoute, "Bot a")
	if next.action() != "send" {
		t.Errorf("the refused request still counts: %s, %v", next.action(), next.waited())
	}
}

// Steady traffic well under a token bucket's rate is never held, however long
// it lasts.
func TestModelDoesNotDrift(t *testing.T) {
	s := newScript()
	for i := 0; i < 500; i++ {
		o := s.arrive(i*1000, "POST", telemetryRoute, "Bot a")
		s.answer(i*1000+80, o, 200, bucket(5, 3, "1.8"), "")
		if o.action() != "send" {
			t.Fatalf("request %d: %s for %s, %v", i, o.action(), o.reason, o.waited())
		}
	}
	s.m.sweep(s.at(500_000 + 3_600_000))
	if len(s.m.queues) != 0 || len(s.m.bots) != 0 {
		t.Errorf("%d queues and %d bots kept once idle", len(s.m.queues), len(s.m.bots))
	}
}

// Each click is answered at once, whatever the others do.
func TestModelNeverHoldsInteractionCallbacks(t *testing.T) {
	s := newScript()
	for i := 0; i < 200; i++ {
		path := "/api/v10/interactions/" + strconv.Itoa(203039963636301824+i) + "/token/callback"
		o := s.arrive(0, "POST", path, "")
		if o.action() != "send" {
			t.Fatalf("callback %d: %s for %s", i, o.action(), o.reason)
		}
	}
}

// When the current proxy holds requests too, those Discord takes then are not
// in the bucket as nirn would have left it: nirn holds as many, about as long,
// and not one window more each time, whatever the order they were taken in.
func TestModelBehindAProxyThatHolds(t *testing.T) {
	for name, order := range map[string][]int{
		"in order": {0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}, "out of order": {3, 7, 1, 11, 4, 0, 9, 2, 10, 5, 8, 6},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScript()
			s.m.latency = 10 * time.Millisecond
			var all []*observed
			for i := 0; i < 12; i++ {
				all = append(all, s.arrive(0, "POST", telemetryRoute, "Bot a"))
			}
			for i, k := range order {
				s.answer(i/5*5000+10*(i%5+1), all[k], 200, bucket(5, 4-i%5, strconv.FormatFloat(5-float64(i%5)/100, 'f', 3, 64)), "")
			}
			s.m.tick(s.at(120_000))
			held := map[int]int{}
			for i, o := range all {
				if !s.done[o] {
					t.Errorf("request %d never settled", i)
				}
				window := int(o.waited() / (5 * time.Second))
				if past := o.waited() - time.Duration(window)*5*time.Second; past > 1200*time.Millisecond {
					t.Errorf("request %d held %v", i, o.waited())
				}
				held[window]++
			}
			if held[0] != 5 || held[1] != 5 || held[2] != 2 {
				t.Errorf("sent in each window: %v, want 5, 5 and 2", held)
			}
		})
	}
}

// A client that goes on after each refusal of the current proxy is not held by
// nirn behind the requests that were refused.
func TestModelHoldsNothingBehindARefusal(t *testing.T) {
	s := newScript()
	var all []*observed
	for i := 0; i < 4; i++ {
		o := s.arrive(i*5, "POST", telemetryRoute, "Bot a")
		o.answer = &upstreamAnswer{at: s.at(i*5 + 2), status: 401, header: http.Header{}, report: upstreamReport{known: true, inferred: true}}
		s.m.answered(o)
		all = append(all, o)
	}
	s.m.tick(s.at(500))
	for i, o := range all {
		if !s.done[o] || o.action() != "send" {
			t.Errorf("request %d: settled %v, %s for %s, %v", i, s.done[o], o.action(), o.reason, o.waited())
		}
	}
}
