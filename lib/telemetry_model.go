package lib

import (
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// The prediction behind the telemetry mode (docs/TELEMETRY.md): what the
// queues would have done with requests another proxy is deciding for. It runs
// on one goroutine, in the order of the events, and touches no request.

const (
	// holdFrom is the wait from which a request counts as held: below it,
	// nothing tells a decision from the time of a round trip.
	holdFrom = 50 * time.Millisecond
	// maxOpen is how long past its answer a request may stay undecided, and
	// maxPending how many of a queue may.
	maxOpen    = time.Minute
	maxPending = 2000
	// refusalGrace is how long after the current proxy refused a request the
	// decision waits: the answer that made it refuse may still be on its way.
	refusalGrace = 100 * time.Millisecond
	// firstLatency stands for Discord's latency before any answer.
	firstLatency = 100 * time.Millisecond
)

const (
	reasonNone     = "none"
	reasonGlobal   = "global"
	reasonRoute    = "route"
	reasonSublimit = "sublimit"
	reasonShared   = "shared"
	reasonQueue    = "queue"
	reasonReserve  = "reserve"
	reasonToken    = "invalid_token"
	reasonWebhook  = "unknown_webhook"
)

// observed is one request as the telemetry mode saw it.
type observed struct {
	// Known when it arrives.
	at       time.Time
	req      *http.Request // its method, URL and headers only
	token    string
	path     string // before what is learned of buckets
	route    string // template
	reserve  int
	maxWait  time.Duration
	badValue bool // a reserve or a max wait nirn refuses

	// Known when it is answered.
	answer *upstreamAnswer
	// lost says its answer will not come: the prediction had no room for it.
	lost atomic.Bool

	// The prediction.
	model   *model
	queue   *modelQueue
	bot     *modelBot
	send    time.Time // when nirn would send it
	reason  string
	refused bool
	booked  bool // holds a place in the bot's global window
	gone    bool // nirn has sent it
	// swapped marks a request Discord refused and one it took, when nirn
	// would have sent the first and held the second: it sends as many.
	swapped bool
	// Bounds known when it arrived: what is learned from refusals later does
	// not apply, for nirn may never have met them.
	floor       time.Time
	floorReason string
}

// upstreamAnswer is what the current proxy did with a request.
type upstreamAnswer struct {
	at     time.Time
	failed bool // no answer at all
	status int
	header http.Header
	resp   *http.Response // status, headers, and the body if one was kept
	report upstreamReport
}

// upstreamReport is what the X-Proxy-* headers said.
type upstreamReport struct {
	known    bool // X-Proxy-Sent was there, or what it says is inferred
	inferred bool
	sent     bool
	failed   bool // an error of its own, whether it had sent the request or not
	waited   bool // X-Proxy-Wait-Ms was there
	wait     time.Duration
	reason   string
}

type modelQueue struct {
	key    modelKey
	known  bool
	limit  int64
	period time.Duration
	// left is what the bucket has once the requests nirn has sent by now are
	// taken from it, spent how many those are since it was last whole, and
	// whole when it is again.
	left  int64
	spent int64
	whole time.Time
	// remaining and full are the same once those it would send later are too.
	remaining int64
	full      time.Time
	// shut is what refusals and emptied buckets impose on the requests to come.
	shut       time.Time
	shutReason string
	free       time.Time // when the request before is answered
	freeReason string
	last       *observed // the last one nirn sent
	pending    []*observed
	unknown    bool // its webhook is
	lastUsed   time.Time
	learned    time.Time // when an answer last told of the bucket
}

type modelKey struct {
	bot  string
	path string
}

type modelBot struct {
	limit        int
	exempt       bool
	sends        []time.Time // sorted
	locked       time.Time
	tokenInvalid time.Time
	lastUsed     time.Time
}

// model predicts. settled is called once for each request answered, when
// what nirn would have done with it is decided.
type model struct {
	queues  map[modelKey]*modelQueue
	bots    map[string]*modelBot
	latency time.Duration
	settled func(*observed)
}

func newModel(settled func(*observed)) *model {
	return &model{queues: map[modelKey]*modelQueue{}, bots: map[string]*modelBot{}, latency: firstLatency, settled: settled}
}

func (m *model) botOf(token string) (string, *modelBot) {
	key, limit, exempt := "", 50, false
	switch {
	case token == "" || HasAuthPrefix(token, "Basic"):
		key, exempt = "none", true
	case HasAuthPrefix(token, "Bearer"):
		key = "bearer:" + token
	default:
		id := botIDFromToken(token)
		if override, ok := globalOverrideMap[id]; ok {
			limit = max(1, int(override))
		}
		key = "bot:" + id
		if id == "" {
			key = "token:" + token
		}
	}
	b := m.bots[key]
	if b == nil {
		b = &modelBot{limit: limit, exempt: exempt}
		m.bots[key] = b
	}
	return key, b
}

// arrive decides on a request as it comes.
func (m *model) arrive(o *observed) {
	key, bot := m.botOf(o.token)
	bot.lastUsed = o.at
	qk := modelKey{key, bucketQueuePath(o.req, o.path)}
	q := m.queues[qk]
	if q == nil {
		q = &modelQueue{key: qk}
		m.queues[qk] = q
	}
	q.lastUsed = o.at
	o.queue, o.bot = q, bot
	m.settle(q, o.at)

	switch {
	case o.badValue:
		o.refused, o.reason = true, reasonReserve
	case o.at.Before(bot.tokenInvalid):
		o.refused, o.reason = true, reasonToken
	case q.unknown:
		o.refused, o.reason = true, reasonWebhook
	}
	if o.refused {
		o.send = o.at
		return
	}
	o.floor, o.floorReason = o.at, reasonNone
	if q.shut.After(o.floor) {
		o.floor, o.floorReason = q.shut, q.shutReason
	}
	if !bot.exempt && !IsInteractionEndpoint(o.req.URL.Path) && bot.locked.After(o.floor) {
		o.floor, o.floorReason = bot.locked, reasonGlobal
	}
	m.place(o)
	if len(q.pending) < maxPending {
		q.pending = append(q.pending, o)
	}
}

// place works out when a request leaves, after the ones already placed.
func (m *model) place(o *observed) {
	q := o.queue
	remaining, full := q.remaining, q.full
	o.send, o.reason = o.floor, o.floorReason
	later := func(at time.Time, reason string) {
		if at.After(o.send) {
			o.send, o.reason = at, reason
		}
	}
	if o.reserve == noReserve {
		later(q.free, q.freeReason)
	}
	if q.known {
		if !o.send.Before(q.full) {
			q.refill(o.send)
		}
		if q.remaining <= 0 || !admits(q.limit, q.remaining, o.reserve) {
			reason := reasonRoute
			if q.remaining > 0 {
				reason = reasonReserve
			}
			later(q.full.Add(resetMargin), reason)
			q.refill(o.send)
		}
	}
	if !o.bot.exempt && !IsInteractionEndpoint(o.req.URL.Path) {
		later(o.bot.room(o.send, o.reserve), reasonGlobal)
	}
	if o.reserve != noReserve && o.send.Sub(o.at) > o.maxWait {
		o.refused, o.reason = true, reasonReserve
		return
	}
	if !o.bot.exempt && !IsInteractionEndpoint(o.req.URL.Path) {
		o.bot.book(o.send)
		o.booked = true
	}
	if o.reserve != noReserve && o.waited() >= holdFrom {
		// Ordinary requests go before it: it takes nothing from them yet.
		q.remaining, q.full = remaining, full
		return
	}
	q.remaining--
	if answered := o.send.Add(m.latency); o.reserve == noReserve || answered.After(q.free) {
		q.free, q.freeReason = answered, reasonQueue
		if o.waited() >= holdFrom {
			// Behind a held request, a request waits for the same thing.
			q.freeReason = o.reason
		}
	}
}

// refill takes the bucket as whole at a time past its reset.
func (q *modelQueue) refill(at time.Time) {
	q.remaining = q.limit
	q.full = at.Add(q.period)
}

// replace places again the requests nirn would still hold, from the time given
// on: that of an answer it would have learned something from, or none when it
// is a request that was never to count.
func (m *model) replace(q *modelQueue, now time.Time) {
	q.remaining, q.full = q.left, q.whole
	var redo []*observed
	for _, o := range q.pending {
		if !o.gone && !o.refused {
			redo = append(redo, o)
			o.bot.release(o)
		}
	}
	// The one nirn sent last is still on its way for as long as an answer
	// takes, unless this is its answer.
	q.free, q.freeReason = now, reasonQueue
	if last := q.last; last != nil {
		answered := last.send.Add(m.latency)
		if last.answer != nil && last.waited() < holdFrom {
			answered = last.answer.at
		}
		if answered.After(now) {
			q.free = answered
		}
	}
	for _, o := range redo {
		if o.floor.Before(now) {
			o.floor, o.floorReason = now, reasonQueue
		}
		if o.answer == nil || !o.answer.neverSent() {
			m.place(o)
			continue
		}
		// It takes nothing from those behind it.
		before := *q
		m.place(o)
		o.bot.release(o)
		q.remaining, q.full, q.free, q.freeReason = before.remaining, before.full, before.free, before.freeReason
	}
}

// release gives back a request's place in the global window.
func (b *modelBot) release(o *observed) {
	if o.booked {
		b.unbook(o.send)
		o.booked = false
	}
}

// answered takes in what the current proxy did with a request.
func (m *model) answered(o *observed) {
	a, q := o.answer, o.queue
	if q == nil {
		return // its arrival was dropped
	}
	// Until now, the requests behind this one were waiting for its answer.
	o.answer = nil
	m.settle(q, a.at)
	if !a.neverSent() && a.status != 429 {
		q.exchange(o)
	}
	o.answer = a
	if a.neverSent() {
		// Discord never saw it: nothing is learned. settle takes it out.
		if a.failed || o.refused || !slices.Contains(q.pending, o) {
			m.withdraw(q, []*observed{o})
		}
		return
	}

	scope := a.header.Get("X-RateLimit-Scope")
	limit, remaining, reset, global, err := parseHeaders(&a.header, scope != "user")
	if a.status == 429 {
		remaining = 0
	}
	// Without its wait, a request only tells Discord's latency when nothing
	// suggests it was held.
	timed := a.report.waited || a.status != 429 && !a.report.failed && len(q.pending) <= 1 && o.waited() < holdFrom
	if took := a.at.Sub(o.at) - a.report.wait; timed && took > 0 && took < 5*time.Second {
		m.latency += (took - m.latency) / 16
	}
	if a.status == 401 && !o.bot.exempt && !carriesToken(o.req.URL.Path) && EnvGet("DISABLE_401_LOCK", "false") != "true" {
		o.bot.tokenInvalid = a.at.Add(tokenLockFor)
	}
	if err == nil && a.status == 429 {
		if global {
			if until := a.at.Add(reset); until.After(o.bot.locked) {
				o.bot.locked = until
			}
		} else if a.report.known {
			wait, sublimit := closesFor(a.resp, scope, remaining, reset)
			reason := reasonRoute
			switch {
			case scope == "shared":
				reason = reasonShared
			case sublimit:
				reason = reasonSublimit
			}
			q.shutUntil(a.at.Add(wait), reason)
		}
	}
	// The answer to a request nirn would still hold is one it would not have,
	// about a bucket that request is not in for it: only a bucket nothing is
	// known of learns from it.
	if err == nil && a.status != 429 && limit > 0 && (o.gone || !q.known) {
		m.learn(q, o, limit, remaining, reset)
	}
	if a.status == 404 && !isInteraction(o.req.URL.Path) && isWebhookPath(o.req.URL.Path) && isUnknownWebhook(a.resp) {
		q.unknown = true
	}
	learnBucket(o.req, q.key.path, a.header, func(name string) {
		key := modelKey{q.key.bot, name}
		if m.queues[key] == nil {
			next := *q
			next.key, next.pending = key, nil
			m.queues[key] = &next
		}
	})
	if o.refused || o.gone && !o.contested() || o.send.Sub(a.at) > maxOpen || !slices.Contains(q.pending, o) {
		m.remove(o)
		m.swap(o)
		m.settled(o)
	}
}

// Of requests that came together, the current proxy may take another first than
// nirn does, and any order is as good. An answered request then takes the place
// of the one nirn has sent and that has no answer yet, which waits in its
// place: otherwise the whole queue would wait for an answer the current proxy
// holds back, not Discord.

// exchange does so for a request whose answer comes.
func (q *modelQueue) exchange(o *observed) {
	k := slices.Index(q.pending, o)
	if k < 0 || o.gone || o.refused || o.reserve != noReserve {
		return
	}
	i := slices.IndexFunc(q.pending, func(p *observed) bool {
		return p.gone && p.answer == nil && p.reserve == noReserve && o.at.Sub(p.send) < holdFrom
	})
	if i >= 0 {
		q.trade(i, k)
	}
}

// taken does so for the i-th request as nirn sends it, when one behind it was
// answered already.
func (q *modelQueue) taken(i int) {
	p := q.pending[i]
	if p.answer != nil || p.reserve != noReserve {
		return
	}
	for k := i + 1; k < len(q.pending); k++ {
		o := q.pending[k]
		if a := o.answer; a != nil && !a.neverSent() && a.status != 429 && !o.gone && !o.refused && o.reserve == noReserve && o.at.Sub(p.send) < holdFrom {
			q.trade(i, k)
			return
		}
	}
}

func (q *modelQueue) trade(i, k int) {
	p, o := q.pending[i], q.pending[k]
	q.pending[i], q.pending[k] = o, p
	o.send, p.send = p.send, o.send
	o.reason, p.reason = p.reason, o.reason
	o.gone, p.gone = p.gone, o.gone
	o.booked, p.booked = p.booked, o.booked
	o.floor, p.floor = p.floor, o.floor
	o.floorReason, p.floorReason = p.floorReason, o.floorReason
	if q.last == p {
		q.last = o
	}
}

// swap looks, for a request Discord refused for its bucket and that nirn would
// have sent, for one it took in the same bucket and that nirn still holds.
func (m *model) swap(o *observed) {
	if !o.contested() {
		return
	}
	for _, p := range o.queue.pending {
		if p.answer != nil && !p.swapped && !p.gone && !p.answer.neverSent() && p.answer.status != 429 && p.send.After(o.send) {
			p.swapped, o.swapped = true, true
			return
		}
	}
}

// contested says whether a request was refused for a bucket another one may
// have taken its place in.
func (o *observed) contested() bool {
	scope := o.answer.header.Get("X-RateLimit-Scope")
	return o.answer.status == 429 && scope != "shared" && scope != "global" && !o.avoided()
}

// avoided says whether nirn would have sent a refused request once the refusal
// had lifted, or not at all.
func (o *observed) avoided() bool {
	return o.refused || !o.send.Before(o.answer.refusalLifts().Add(-liftTolerance))
}

// neverSent says whether the current proxy kept a request from Discord.
func (a *upstreamAnswer) neverSent() bool {
	return a.failed || a.report.known && !a.report.sent
}

// withdraw takes out requests that never reached Discord: their clients will
// send them again, which is when they count.
func (m *model) withdraw(q *modelQueue, gone []*observed) {
	for _, o := range gone {
		if o == q.last {
			q.last = nil
		}
		if o.gone {
			o.gone = false
			q.left++
			q.spent--
		}
	}
	m.replace(q, time.Time{})
	for _, o := range gone {
		m.remove(o)
		o.bot.release(o)
	}
	for _, o := range gone {
		m.settled(o)
	}
}

// learn updates a bucket from an answer. Requests Discord already counted but
// nirn would still hold are given back.
func (m *model) learn(q *modelQueue, o *observed, limit, remaining int64, reset time.Duration) {
	now := o.answer.at
	early := int64(0)
	for _, p := range q.pending {
		if !p.gone && !p.refused && (p.answer == nil || !p.answer.neverSent()) {
			early++
		}
	}
	if early == 0 {
		q.spent = limit - remaining
	}
	q.known, q.limit = true, limit
	q.period = max(q.period, reset)
	q.whole = now.Add(reset)
	q.left = min(remaining+early, limit-q.spent)
	if early == 0 || o.at.After(q.learned) {
		// Not one of several on their way together, whose answers come in any
		// order.
		q.left = max(q.left, remaining)
	}
	q.learned = now
	m.replace(q, now)
}

func (q *modelQueue) shutUntil(at time.Time, reason string) {
	if at.After(q.shut) {
		q.shut, q.shutReason = at, reason
	}
}

// settle reports the requests that were answered and that nirn would by now
// have sent, and forgets the rest of those it has sent.
func (m *model) settle(q *modelQueue, now time.Time) {
	kept := q.pending[:0]
	var done, never []*observed
	waiting := false // for the answer to a request nirn has sent
	for i := range q.pending {
		o := q.pending[i]
		if !o.gone && !o.refused && !o.send.After(now) && !(waiting && o.reserve == noReserve) {
			q.taken(i)
			o = q.pending[i]
			o.gone = true
			if q.known && !o.send.Before(q.whole) {
				q.left, q.spent, q.whole = q.limit, 0, o.send.Add(q.period)
			}
			q.left--
			q.spent++
		}
		if o.gone && o.reserve == noReserve && (q.last == nil || !o.send.Before(q.last.send)) {
			q.last = o
		}
		if o.answer == nil && o.lost.Load() {
			if !o.gone && !o.refused {
				kept = append(kept, o)
			}
			continue // counted as sent, and nothing to compare
		}
		waiting = waiting || o.gone && o.answer == nil
		if o.answer != nil && o.answer.neverSent() {
			if now.Sub(o.answer.at) >= refusalGrace {
				never = append(never, o)
			}
			kept = append(kept, o)
			continue
		}
		if o.answer != nil && now.Sub(o.answer.at) < refusalGrace && o.contested() {
			kept = append(kept, o)
			continue
		}
		if o.answer != nil && (o.gone || now.Sub(o.answer.at) > maxOpen) {
			done = append(done, o)
			continue
		}
		kept = append(kept, o)
	}
	clear(q.pending[len(kept):])
	q.pending = kept
	for _, o := range done {
		m.swap(o)
		m.settled(o)
	}
	if len(never) > 0 {
		m.withdraw(q, never)
	}
}

func (m *model) remove(o *observed) {
	q := o.queue
	if i := slices.Index(q.pending, o); i >= 0 {
		q.pending = slices.Delete(q.pending, i, i+1)
	}
}

// tick settles what no event would, and forgets what is no longer used.
func (m *model) tick(now time.Time) {
	for _, q := range m.queues {
		m.settle(q, now)
	}
}

func (m *model) sweep(now time.Time) {
	const idle = 10 * time.Minute
	for key, q := range m.queues {
		if len(q.pending) == 0 && now.Sub(q.lastUsed) > idle && now.After(q.full) && now.After(q.shut) {
			delete(m.queues, key)
		}
	}
	for key, b := range m.bots {
		if now.Sub(b.lastUsed) > idle && now.After(b.locked) {
			delete(m.bots, key)
		}
	}
}

const modelWindow = time.Second + globalWindowMargin

// room is the first time from at on when the bot's global window takes one
// more request.
func (b *modelBot) room(at time.Time, reserve int) time.Time {
	keep := b.limit - 1
	if reserve != noReserve {
		keep = max(0, keep-int(reserved(int64(b.limit), reserve)))
	}
	for {
		from := sort.Search(len(b.sends), func(i int) bool { return b.sends[i].After(at.Add(-modelWindow)) })
		to := sort.Search(len(b.sends), func(i int) bool { return b.sends[i].After(at) })
		if to-from <= keep {
			return at
		}
		at = b.sends[to-keep-1].Add(modelWindow)
	}
}

func (b *modelBot) book(at time.Time) {
	// What left the window before every request still to come is of no use.
	if n := len(b.sends); n > 4*b.limit {
		old := sort.Search(n, func(i int) bool { return b.sends[i].After(b.lastUsed.Add(-2 * modelWindow)) })
		b.sends = slices.Delete(b.sends, 0, old)
	}
	i := sort.Search(len(b.sends), func(i int) bool { return b.sends[i].After(at) })
	b.sends = slices.Insert(b.sends, i, at)
}

func (b *modelBot) unbook(at time.Time) {
	i := sort.Search(len(b.sends), func(i int) bool { return !b.sends[i].Before(at) })
	if i < len(b.sends) && b.sends[i].Equal(at) {
		b.sends = slices.Delete(b.sends, i, i+1)
	}
}

func hasRateLimitHeaders(h http.Header) bool {
	return h.Get("X-RateLimit-Bucket") != "" || h.Get("X-RateLimit-Scope") != "" || h.Get("X-RateLimit-Global") != ""
}

func isWebhookPath(path string) bool {
	return strings.HasPrefix(trimAPIPrefix(path), "/"+MajorWebhooks+"/")
}

// routeTemplate names a request's route without its ids.
func routeTemplate(req *http.Request) string {
	if route, _ := matchRoute(req.Method, req.URL.Path); route != nil {
		return route.Path
	}
	return "other"
}

// refusalLifts is when a 429 stops, as told by its answer.
func (a *upstreamAnswer) refusalLifts() time.Time {
	return a.at.Add(max(refusalWait(a.resp), 0))
}

// waited is how long nirn would have held the request.
func (o *observed) waited() time.Duration {
	return time.Duration(math.Max(0, float64(o.send.Sub(o.at))))
}

// action names what nirn would have done.
func (o *observed) action() string {
	switch {
	case o.refused:
		return "refuse"
	case o.waited() >= holdFrom:
		return "hold"
	}
	return "send"
}
