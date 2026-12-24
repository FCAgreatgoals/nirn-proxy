package lib

import (
	"context"
	"errors"
	"github.com/Clever/leakybucket"
	"github.com/Clever/leakybucket/memory"
	"github.com/sirupsen/logrus"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type QueueItem struct {
	Req      *http.Request
	Res      *http.ResponseWriter
	doneChan chan *http.Response
	errChan  chan error
	// reserve is the share of capacity this request leaves to other traffic,
	// noReserve for ordinary traffic.
	reserve int
	// queued is when the request reached its bucket's queue, and maxWait how
	// long its reserve may hold it from then.
	queued  time.Time
	maxWait time.Duration
	// counted once the request was held at least once; unwatch stops waking
	// the bucket's goroutine when its client gives up.
	counted bool
	unwatch func() bool
	// movedTo is the queue that counts this request as pending besides the one
	// it came to, which handed it over.
	movedTo *QueueChannel
}

type QueueChannel struct {
	ch chan *QueueItem
	// bulk holds the requests that carry a reserve, served only when ch is
	// empty and the bucket leaves them room; held are the ones taken from it,
	// lowest reserve first, and wake stirs the goroutine when one's client
	// gives up.
	bulk     chan *QueueItem
	held     []*QueueItem
	wake     chan struct{}
	lastUsed time.Time
	// pending counts the requests not answered yet, and busyUntil is until
	// when, in Unix nanoseconds, the bucket is worth remembering: shut, or not
	// whole again.
	pending   atomic.Int64
	busyUntil atomic.Int64
	// globalUntil is until when the global limit holds globalFirst back, the
	// first of held when it was last tried.
	globalFirst *QueueItem
	globalUntil time.Time
	draining    <-chan struct{}
	// handed is what other queues learned of this one's bucket since it last
	// looked, and first an ordinary request taken from ch before it did.
	handedMu sync.Mutex
	handed   *bucketState
	first    *QueueItem
}

type RequestQueue struct {
	sync.RWMutex
	globalLockedUntil *int64
	// bucket path hash as key
	queues       map[uint64]*QueueChannel
	processor    func(ctx context.Context, item *QueueItem) (*http.Response, error)
	globalBucket leakybucket.Bucket
	// bufferSize Defines the size of the request channel buffer for each bucket
	bufferSize int
	user       *BotUserResponse
	identifier string
	// isTokenInvalid is until when, in Unix nanoseconds, requests are answered
	// 401 here because Discord refused the token.
	isTokenInvalid *int64
	botLimit       uint
	queueType      QueueType
	// takeGlobal spends one request of the bot's global limit, with the
	// request's reserve; nil for queues the global limit does not apply to.
	takeGlobal func(ctx context.Context, reserve int) error
	// tryGlobal does the same without waiting: it says how long to wait when
	// the reserve does not allow it.
	tryGlobal func(ctx context.Context, reserve int) (time.Duration, error)
	// tryGlobalHere is tryGlobal, but fails rather than ask another node.
	tryGlobalHere func(ctx context.Context, reserve int) bool
	// tellGlobal shares a global 429 with the bot's other queues.
	tellGlobal func(wait time.Duration)
	// draining is closed when the proxy shuts down.
	draining <-chan struct{}
	// destroyed says that nothing would close a queue opened from now on.
	destroyed bool
}

func NewRequestQueue(processor func(ctx context.Context, item *QueueItem) (*http.Response, error), token string, bufferSize int) (*RequestQueue, error) {
	queueType := NoAuth
	var user *BotUserResponse
	var err error
	globalLocked := new(int64)
	switch {
	case HasAuthPrefix(token, "Bearer"):
		queueType = Bearer
	case token != "" && !HasAuthPrefix(token, "Basic"):
		user, err = identifyBot(token, globalLocked)
		if err != nil {
			return nil, err
		}
	}

	limit, err := GetBotGlobalLimit(token, user)
	if err != nil {
		return nil, err
	}
	memStorage := memory.New()
	globalBucket, _ := memStorage.Create("global", limit, 1*time.Second)

	identifier := "NoAuth"
	if user != nil {
		queueType = Bot
		identifier = user.Username + "#" + user.Discrim
	}

	if queueType == Bearer {
		identifier = "Bearer"
	}

	ret := &RequestQueue{
		queues:            make(map[uint64]*QueueChannel),
		processor:         processor,
		globalBucket:      globalBucket,
		globalLockedUntil: globalLocked,
		bufferSize:        bufferSize,
		user:              user,
		identifier:        identifier,
		isTokenInvalid:    new(int64),
		botLimit:          limit,
		queueType:         queueType,
	}

	if queueType != Bearer {
		logger.WithFields(logrus.Fields{"globalLimit": limit, "identifier": identifier, "bufferSize": bufferSize}).Info("Created new queue")
		// Only sweep bot queues, bearer queues get completely destroyed and hold way less endpoints
		go ret.tickSweep()
	} else {
		logger.WithFields(logrus.Fields{"globalLimit": limit, "identifier": identifier, "bufferSize": bufferSize}).Debug("Created new bearer queue")
	}

	return ret, nil
}

func (q *RequestQueue) destroy() {
	q.Lock()
	defer q.Unlock()
	logger.Debug("Destroying queue")
	q.destroyed = true
	for _, val := range q.queues {
		close(val.ch)
		close(val.bulk)
	}
}

// busy says whether a queue still holds requests, or a bucket that is not
// whole: swept, the next request would find a new queue that knows nothing of
// it, and be sent at once.
func (ch *QueueChannel) busy(now time.Time) bool {
	return ch.pending.Load() > 0 || now.UnixNano() < ch.busyUntil.Load()
}

func (q *RequestQueue) sweep() {
	q.Lock()
	defer q.Unlock()
	logger.Info("Sweep start")
	sweptEntries := 0
	for key, val := range q.queues {
		if time.Since(val.lastUsed) > 10*time.Minute && !val.busy(time.Now()) {
			close(val.ch)
			close(val.bulk)
			delete(q.queues, key)
			sweptEntries++
		}
	}
	logger.WithFields(logrus.Fields{"sweptEntries": sweptEntries}).Info("Finished sweep")
}

func (q *RequestQueue) tickSweep() {
	t := time.NewTicker(5 * time.Minute)

	for range t.C {
		q.sweep()
	}
}

func safeSend(queue *QueueChannel, value *QueueItem) {
	defer func() {
		if recover() != nil {
			Generate429(value.Res)
			value.errChan <- errors.New("failed to send due to closed channel, sending 429 for client to retry")
		}
	}()

	if value.reserve != noReserve {
		queue.bulk <- value
		return
	}
	queue.ch <- value
}

func (q *RequestQueue) Queue(req *http.Request, res *http.ResponseWriter, path string) error {
	if logger.IsLevelEnabled(logrus.TraceLevel) {
		logger.WithFields(logrus.Fields{
			"bucket": redactPath(path),
			"path":   redactPath(req.URL.Path),
			"method": req.Method,
		}).Trace("Inbound request")
	}

	ch := q.getQueueChannel(path)

	// Buffered: safeSend answers on this goroutine, which only reads them after.
	doneChan := make(chan *http.Response, 1)
	errChan := make(chan error, 1)

	// The queue manager has already refused a malformed reserve or max wait.
	reserve, _ := parseReserve(req.Header)
	maxWait, _ := parseMaxWait(req.Header)
	ch.pending.Add(1)
	defer ch.pending.Add(-1)
	item := &QueueItem{Req: req, Res: res, doneChan: doneChan, errChan: errChan, reserve: reserve, queued: time.Now(), maxWait: maxWait}
	defer func() {
		if item.movedTo != nil {
			item.movedTo.pending.Add(-1)
		}
	}()
	safeSend(ch, item)

	select {
	case <-doneChan:
		return nil
	case err := <-errChan:
		return err
	}
}

// handOver passes a request on to the queue of its route's bucket when that was
// learned after the request came to this one, and says whether it did. Served
// here, it would go into the bucket beside the requests of that queue.
//
// Only a queue not named after a bucket hands over, so a request moves once
// at most, even where Discord answers one route with two buckets in turn.
func (q *RequestQueue) handOver(item *QueueItem, path string) bool {
	if strings.HasPrefix(path, bucketQueuePrefix) {
		return false
	}
	name := bucketQueuePath(item.Req, path)
	if name == path {
		return false
	}
	to := q.getQueueChannel(name)
	to.pending.Add(1)
	item.movedTo = to
	safeSend(to, item)
	return true
}

func (q *RequestQueue) getQueueChannel(path string) *QueueChannel {
	return q.queueChannelFrom(path, &bucketState{})
}

// queueChannelFrom returns the queue of a path, which starts from state, or
// takes it into account if it exists.
func (q *RequestQueue) queueChannelFrom(path string, state *bucketState) *QueueChannel {
	pathHash := HashCRC64(path)
	t := time.Now()
	q.Lock()
	defer q.Unlock()
	ch, ok := q.queues[pathHash]
	if !ok && q.destroyed {
		// Closed already: whoever queues there is told to retry.
		ch = &QueueChannel{ch: make(chan *QueueItem), bulk: make(chan *QueueItem)}
		close(ch.ch)
		close(ch.bulk)
		return ch
	}
	if !ok {
		ch = &QueueChannel{
			ch:       make(chan *QueueItem, q.bufferSize),
			bulk:     make(chan *QueueItem, q.bufferSize),
			wake:     make(chan struct{}, 1),
			lastUsed: t,
			draining: q.draining,
		}
		q.queues[pathHash] = ch
		// It's important that we only have 1 goroutine per channel
		go q.subscribe(ch, path, pathHash, state)
	} else {
		ch.lastUsed = t
		ch.hand(state)
	}
	return ch
}

func parseHeaders(headers *http.Header, preferRetryAfter bool) (int64, int64, time.Duration, bool, error) {
	if headers == nil {
		return 0, 0, 0, false, errors.New("null headers")
	}

	// Named as net/http stores them: Get allocates to rewrite any other name.
	limit := headers.Get("X-Ratelimit-Limit")
	remaining := headers.Get("X-Ratelimit-Remaining")
	resetAfter := headers.Get("X-Ratelimit-Reset-After")
	retryAfter := headers.Get("Retry-After")
	if resetAfter == "" || (preferRetryAfter && retryAfter != "") {
		// Globals return no x-ratelimit-reset-after headers, shared ratelimits have a wrong reset-after
		// this is the best option without parsing the body
		resetAfter = headers.Get("Retry-After")
	}
	isGlobal := headers.Get("X-Ratelimit-Global") == "true"

	var resetParsed float64
	var reset time.Duration = 0
	var err error
	if resetAfter != "" {
		resetParsed, err = strconv.ParseFloat(resetAfter, 64)
		if err != nil {
			return 0, 0, 0, false, err
		}

		// Convert to MS instead of seconds to preserve decimal precision
		reset = time.Duration(int(resetParsed*1000)) * time.Millisecond
	}

	if isGlobal {
		return 0, 0, reset, isGlobal, nil
	}

	if limit == "" {
		return 0, 0, reset, false, nil
	}

	limitParsed, err := strconv.ParseInt(limit, 10, 32)
	if err != nil {
		return 0, 0, 0, false, err
	}

	remainingParsed, err := strconv.ParseInt(remaining, 10, 32)
	if err != nil {
		return 0, 0, 0, false, err
	}

	return limitParsed, remainingParsed, reset, isGlobal, nil
}

func return404webhook(item *QueueItem) {
	res := *item.Res
	res.Header().Set("content-type", "application/json")
	res.Header().Set("generated-by-proxy", "true")
	res.WriteHeader(404)
	body := "{\n  \"message\": \"Unknown Webhook\",\n  \"code\": 10015\n}"
	_, err := res.Write([]byte(body))
	if err != nil {
		item.errChan <- err
		return
	}
	item.doneChan <- nil

}

// write401 answers as Discord does to a token it does not know.
func write401(res http.ResponseWriter) error {
	res.Header().Set("content-type", "application/json")
	res.Header().Set("generated-by-proxy", "true")
	res.WriteHeader(401)
	_, err := res.Write([]byte("{\n\t\"message\": \"401: Unauthorized\",\n\t\"code\": 0\n}"))
	return err
}

func return401(item *QueueItem) {
	if err := write401(*item.Res); err != nil {
		item.errChan <- err
		return
	}
	item.doneChan <- nil
}

func isInteraction(url string) bool {
	parts := strings.Split(strings.SplitN(url, "?", 2)[0], "/")
	for _, p := range parts {
		if len(p) > 128 {
			return true
		}
	}
	return false
}

// waitForGlobal holds an ordinary request until the bot's global limit lets it
// go, and spends it, or until its client gives up. A global lock holds
// everything but interaction answers, which the global limit does not apply to.
func (q *RequestQueue) waitForGlobal(ctx context.Context, item *QueueItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if IsInteractionEndpoint(item.Req.URL.Path) {
		return nil
	}
	if err := waitGlobal(ctx, q.globalLockedUntil); err != nil {
		return err
	}
	if q.takeGlobal == nil {
		return nil
	}
	return q.takeGlobal(ctx, item.reserve)
}

// passesGlobal is waitForGlobal when there is nothing to wait for, nearly
// always: it spends the global limit if that takes no wait, and otherwise
// leaves it as it is and says no.
func (q *RequestQueue) passesGlobal(ctx context.Context, item *QueueItem) bool {
	switch {
	case ctx.Err() != nil:
		return false
	case IsInteractionEndpoint(item.Req.URL.Path):
		return true
	case time.Now().UnixNano() < atomic.LoadInt64(q.globalLockedUntil):
		return false
	case q.takeGlobal == nil:
		return true
	}
	return q.tryGlobalHere != nil && q.tryGlobalHere(ctx, item.reserve)
}

// spendHeld is waitForGlobal for a request held by its reserve: it never
// waits, but says how long to.
func (q *RequestQueue) spendHeld(item *QueueItem) (time.Duration, error) {
	if IsInteractionEndpoint(item.Req.URL.Path) {
		return 0, nil
	}
	if wait := time.Until(time.Unix(0, atomic.LoadInt64(q.globalLockedUntil))); wait > 0 {
		return wait, nil
	}
	if q.tryGlobal == nil {
		return 0, nil
	}
	return q.tryGlobal(item.Req.Context(), item.reserve)
}

func (q *RequestQueue) subscribe(ch *QueueChannel, path string, pathHash uint64, state *bucketState) {
	// This function has 1 goroutine for each bucket path
	// Locking here is not needed

	//Only used for logging
	var prevRem int64 = 0
	var prevReset time.Duration = 0

	// Fail fast path for webhook 404s
	var ret404 = false
	defer ch.dropHeld()
	for {
		ch.busyUntil.Store(max(state.closed.UnixNano(), state.full.UnixNano()))
		item, ok := ch.next(state, q.spendHeld)
		if !ok {
			return
		}
		if q.handOver(item, path) {
			continue
		}
		ctx := context.WithValue(item.Req.Context(), "identifier", q.identifier)
		if ret404 {
			return404webhook(item)
			continue
		}

		if tokenLocked(q.isTokenInvalid) {
			return401(item)
			continue
		}

		// A held request left its lane with the global limit already spent.
		if item.reserve == noReserve && !q.passesGlobal(ctx, item) {
			err := ch.attend(ctx, state, func(ctx context.Context) error { return q.waitForGlobal(ctx, item) })
			if err == errDraining {
				// It still goes if it has nothing to wait for.
				var wait time.Duration
				if wait, err = q.spendHeld(item); err == nil && wait > 0 {
					refuse(item, wait, errDraining)
					continue
				}
			}
			if err != nil {
				Generate429(item.Res)
				item.errChan <- err
				continue
			}
		}

		resp, err := q.processor(ctx, item)
		if err != nil {
			if !isDialError(err) {
				state.unanswered(time.Now())
			}
			item.errChan <- err
			continue
		}

		scope := resp.Header.Get("X-Ratelimit-Scope")

		limit, remaining, resetAfter, isGlobal, err := parseHeaders(&resp.Header, scope != "user")
		if err == nil && !isGlobal {
			if resp.StatusCode == 429 {
				remaining = 0
			}
			state.observe(limit, remaining, resetAfter, time.Now())
		}

		if isGlobal {
			if lockGlobal(q.globalLockedUntil, time.Now().Add(resetAfter)) {
				logger.WithFields(logrus.Fields{
					"until":      time.Now().Add(resetAfter),
					"resetAfter": resetAfter,
				}).Warn("Global reached, locking")
				if q.tellGlobal != nil {
					q.tellGlobal(resetAfter)
				}
			}
		}

		if err != nil {
			item.errChan <- err
			continue
		}
		item.doneChan <- resp

		trackInvalidRequest(resp.StatusCode, scope, q.identifier, path)

		if resp.StatusCode == 429 && scope != "shared" {
			logger.WithFields(logrus.Fields{
				"prevRemaining":  prevRem,
				"prevResetAfter": prevReset,
				"remaining":      remaining,
				"resetAfter":     resetAfter,
				"bucket":         redactPath(path),
				"route":          redactPath(item.Req.URL.Path),
				"method":         item.Req.Method,
				"isGlobal":       isGlobal,
				"pathHash":       pathHash,
				// TODO: Remove this when 429s are not a problem anymore
				"discordBucket":  resp.Header.Get("x-ratelimit-bucket"),
				"ratelimitScope": resp.Header.Get("x-ratelimit-scope"),
			}).Warn("Unexpected 429")
		}

		if resp.StatusCode == 404 && strings.HasPrefix(trimAPIPrefix(item.Req.URL.Path), "/webhooks/") && !isInteraction(item.Req.URL.String()) && isUnknownWebhook(resp) {
			logger.WithFields(logrus.Fields{
				"bucket": redactPath(path),
				"route":  redactPath(item.Req.URL.Path),
				"method": item.Req.Method,
			}).Info("Setting fail fast 404 for webhook")
			ret404 = true
		}

		if resp.StatusCode == 401 && !isInteraction(item.Req.URL.String()) && q.queueType != NoAuth {
			// Lock this queue for a while
			logger.WithFields(logrus.Fields{
				"bucket":     redactPath(path),
				"route":      redactPath(item.Req.URL.Path),
				"method":     item.Req.Method,
				"identifier": q.identifier,
				"status":     resp.StatusCode,
			}).Error("Received 401 during normal operation, assuming token is invalidated, answering 401 for a while")

			if EnvGet("DISABLE_401_LOCK", "false") != "true" {
				lockToken(q.isTokenInvalid)
			}
		}

		wait, sublimit := closesFor(resp, path, scope, remaining, resetAfter)
		if sublimit {
			// Only this queue waits: renames have one of their own, so the
			// channel's other edits keep flowing.
			logger.WithFields(logrus.Fields{
				"bucket":     redactPath(path),
				"method":     item.Req.Method,
				"holdFor":    wait,
				"resetAfter": resetAfter,
			}).Warn("Sublimit hit, holding this route until it lifts")
		}
		state.closeFor(wait, time.Now())
		// Last, so that the queue the route moves to starts from this state.
		learnBucket(item.Req, path, resp.Header, func(name string) {
			if name != path {
				known := *state
				q.queueChannelFrom(name, &known)
			}
		})
		prevRem, prevReset = remaining, resetAfter
	}
}

// closesFor is how long an answer shuts the queue it came to, and whether for
// a limit its bucket does not announce.
func closesFor(resp *http.Response, path, scope string, remaining int64, resetAfter time.Duration) (time.Duration, bool) {
	refused := resp.StatusCode == 429
	// Prevent reaction bucket from being stuck
	if refused && scope == "shared" && (path == "/channels/!/messages/!/reactions/!modify" || path == "/channels/!/messages/!/reactions/!/!") {
		return 0, false
	}
	if remaining != 0 && !refused {
		return 0, false
	}
	// Only a reset Discord announced gets the margin: an answer without rate
	// limit headers reads as nothing left and nothing to wait.
	wait := resetAfter
	if wait > 0 {
		wait += resetMargin
	}
	if !refused {
		return wait, false
	}
	retry := refusalWait(resp)
	if scope == "shared" && retry > wait {
		// The resource's own limit, which the bucket's reset says nothing
		// of: wait what Discord asked for.
		wait = retry
	}
	if hold := sublimitHold(retry, scope, resetAfter); hold >= wait && hold > 0 {
		return hold, true
	}
	return wait, false
}
