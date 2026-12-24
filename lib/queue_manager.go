package lib

import (
	"context"
	"encoding/json"
	"errors"
	lru "github.com/hashicorp/golang-lru"
	"github.com/hashicorp/memberlist"
	"github.com/sirupsen/logrus"
	"math"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type QueueType int64

const (
	Bot QueueType = iota
	NoAuth
	Bearer
)

// Some routes that have @me on the path don't really spread out through the cluster, causing issues
// and exacerbating tail latency hits from Discord. Only routes with no ratelimit headers should be put here
var pathsToRouteLocally = map[uint64]struct{}{
	HashCRC64("/users/@me/channels"): {},
	HashCRC64("/users/@me"):          {},
}

type QueueManager struct {
	sync.RWMutex
	queues                   map[string]*RequestQueue
	identifying              map[string]*identification
	refused                  refusedTokens
	draining                 chan struct{}
	drainOnce                sync.Once
	bearerQueues             *lru.Cache
	bearerMu                 sync.RWMutex
	bufferSize               int
	cluster                  *memberlist.Memberlist
	clusterGlobalRateLimiter *ClusterGlobalRateLimiter
	orderedClusterMembers    []string
	nameToAddressMap         map[string]string
	localNodeName            string
	localNodeIP              string
	localNodeProxyListenAddr string
	aside                    asidePeers
	// relays ends the relays still waiting on another node once the proxy has
	// been shutting down for long enough to let those sent finish.
	relays    context.Context
	endRelays context.CancelFunc
}

func onEvictLruItem(key interface{}, value interface{}) {
	go value.(*RequestQueue).destroy()
}

func NewQueueManager(bufferSize int, maxBearerLruSize int) *QueueManager {
	bearerMap, err := lru.NewWithEvict(maxBearerLruSize, onEvictLruItem)

	if err != nil {
		panic(err)
	}

	relays, endRelays := context.WithCancel(context.Background())
	q := &QueueManager{
		relays:                   relays,
		endRelays:                endRelays,
		queues:                   make(map[string]*RequestQueue),
		bearerQueues:             bearerMap,
		bufferSize:               bufferSize,
		cluster:                  nil,
		clusterGlobalRateLimiter: NewClusterGlobalRateLimiter(),
		draining:                 make(chan struct{}),
	}

	return q
}

func (m *QueueManager) drain() {
	m.drainOnce.Do(func() {
		close(m.draining)
		time.AfterFunc(contextTimeout, m.endRelays)
	})
}

// Shutdown answers a 429 to the requests that would wait, for their clients to
// send them again elsewhere or later, and leaves the cluster. Those already on
// their way to Discord are left to finish.
func (m *QueueManager) Shutdown() {
	m.drain()
	if m.cluster != nil {
		// Nobody hears it when the whole cluster stops at once, and Docker
		// kills a container ten seconds after asking it to stop.
		m.cluster.Leave(3 * time.Second)
	}
}

func (m *QueueManager) reindexMembers() {
	if m.cluster == nil {
		logger.Warn("reindexMembers called but cluster is nil")
		return
	}

	m.Lock()
	defer m.Unlock()
	m.bearerMu.Lock()
	defer m.bearerMu.Unlock()

	members := m.cluster.Members()
	var orderedMembers []string
	nameToAddressMap := make(map[string]string)
	for _, m := range members {
		orderedMembers = append(orderedMembers, m.Name)
		nameToAddressMap[m.Name] = nodeProxyAddr(m)
	}
	sort.Strings(orderedMembers)

	m.orderedClusterMembers = orderedMembers
	m.nameToAddressMap = nameToAddressMap
}

func (m *QueueManager) onNodeJoin(node *memberlist.Node) {
	// Running in goroutine prevents a deadlock inside memberlist
	go m.reindexMembers()
}
func (m *QueueManager) onNodeLeave(node *memberlist.Node) {
	// Running in goroutine prevents a deadlock inside memberlist
	go m.reindexMembers()
}

func (m *QueueManager) GetEventDelegate() *NirnEvents {
	return &NirnEvents{
		OnJoin:  m.onNodeJoin,
		OnLeave: m.onNodeLeave,
	}
}

func (m *QueueManager) SetCluster(cluster *memberlist.Memberlist, proxyPort string) {
	m.cluster = cluster
	m.localNodeName = cluster.LocalNode().Name
	m.localNodeIP = cluster.LocalNode().Addr.String()
	m.localNodeProxyListenAddr = net.JoinHostPort(m.localNodeIP, proxyPort)
	m.reindexMembers()
}

func (m *QueueManager) calculateRoute(pathHash uint64) string {
	if m.cluster == nil {
		// Route to self, proxy in stand-alone mode
		return ""
	}

	if pathHash == 0 {
		return ""
	}

	if _, ok := pathsToRouteLocally[pathHash]; ok {
		return ""
	}

	m.RLock()
	defer m.RUnlock()
	m.bearerMu.RLock()
	defer m.bearerMu.RUnlock()

	members := m.aside.filter(m.orderedClusterMembers, m.nameToAddressMap, time.Now())

	if len(members) == 0 {
		return ""
	}

	addr := m.nameToAddressMap[hrwOwner(pathHash, members)]
	if addr == m.localNodeProxyListenAddr {
		return ""
	}
	return addr
}

func (m *QueueManager) routeRequest(ctx context.Context, addr string, req *http.Request) (*http.Response, error) {
	// The encoded path, for the same reason as in ProcessRequest: the node
	// that owns the bucket must receive the path the client sent.
	nodeReq, err := http.NewRequestWithContext(ctx, req.Method, "http://"+addr+withQuery(req.URL.EscapedPath(), req.URL.RawQuery), req.Body)
	if err != nil {
		return nil, err
	}
	nodeReq.Header = req.Header.Clone()
	dropHopByHop(nodeReq.Header)
	if req.ContentLength > 0 {
		nodeReq.ContentLength = req.ContentLength
	}
	nodeReq.Header.Set("nirn-routed-to", addr)

	logger.WithFields(logrus.Fields{
		"to":     addr,
		"path":   redactPath(req.URL.Path),
		"method": req.Method,
	}).Trace("Routing request to node in cluster")
	resp, err := peerClient.Do(nodeReq)
	err = redactURLError(err, req.URL.Path)
	logger.WithFields(logrus.Fields{
		"to":     addr,
		"path":   redactPath(req.URL.Path),
		"method": req.Method,
	}).Trace("Received response from node")
	if err == nil {
		m.aside.clear(addr)
		RequestsRoutedSent.Inc()
	} else {
		RequestsRoutedError.Inc()
	}

	return resp, err
}

func Generate429(resp *http.ResponseWriter) {
	writeProxy429(resp, time.Second, "You are being rate limited.")
}

// writeProxy429 answers with a 429 of the proxy's own, shaped like Discord's,
// that asks the client to wait wait.
func writeProxy429(resp *http.ResponseWriter, wait time.Duration, message string) {
	writer := *resp
	seconds := wait.Seconds()
	writer.Header().Set("generated-by-proxy", "true")
	writer.Header().Set("x-ratelimit-scope", "user")
	writer.Header().Set("x-ratelimit-limit", "1")
	writer.Header().Set("x-ratelimit-remaining", "0")
	writer.Header().Set("x-ratelimit-reset", strconv.FormatFloat(float64(time.Now().Add(wait).UnixMilli())/1000, 'f', 3, 64))
	// Upstream wrote "x-ratelimit-after", a header Discord never sends, so a
	// client pacing itself on X-RateLimit-Reset-After found nothing here.
	writer.Header().Set("x-ratelimit-reset-after", strconv.FormatFloat(seconds, 'f', 3, 64))
	// Retry-After is in whole seconds, rounded up so that it never asks for
	// less than the body does.
	writer.Header().Set("retry-after", strconv.FormatInt(int64(math.Ceil(seconds)), 10))
	writer.Header().Set("content-type", "application/json")
	writer.WriteHeader(429)
	body, _ := json.Marshal(map[string]any{"global": false, "message": message, "retry_after": math.Round(seconds*1000) / 1000})
	writer.Write(body)
}

// bindGlobal gives a queue the way to spend its bot's global limit, which it
// does right before each request goes to Discord: spent when the request
// arrived, the limit let the requests that waited in their bucket's queue
// reach Discord together, far more of them in a second than it allows.
func (m *QueueManager) bindGlobal(q *RequestQueue) {
	q.draining = m.draining
	if q.identifier == "NoAuth" {
		return
	}
	var botHash uint64 = 0
	if q.user != nil {
		botHash = HashCRC64(q.user.Id)
	}
	if q.queueType == Bearer {
		// Each user's token has its own limit, counted on this node, which
		// all of its requests come to.
		own := newGlobalWindow(q.botLimit, time.Second+globalWindowMargin)
		q.takeGlobal = own.wait
		q.tryGlobal = func(_ context.Context, reserve int) (time.Duration, error) { return own.try(reserve), nil }
		q.tryGlobalHere = func(_ context.Context, reserve int) bool { return own.try(reserve) == 0 }
		return
	}
	spend := func(ctx context.Context, reserve int, try bool) (time.Duration, error) {
		globalRouteTo := m.calculateRoute(botHash)
		for globalRouteTo != "" {
			wait, err := m.clusterGlobalRateLimiter.FireGlobalRequest(ctx, globalRouteTo, botHash, q.botLimit, reserve, try)
			if err == nil {
				m.aside.clear(globalRouteTo)
				return wait, nil
			}
			if !isDialError(err) {
				ErrorCounter.Inc()
				return 0, err
			}
			m.setAside(globalRouteTo, logger.WithField("function", "FireGlobalRequest"))
			globalRouteTo = m.calculateRoute(botHash)
		}
		if try {
			return m.clusterGlobalRateLimiter.Try(botHash, q.botLimit, reserve), nil
		}
		return 0, m.clusterGlobalRateLimiter.Take(ctx, botHash, q.botLimit, reserve)
	}
	// The lock of this queue only stops the requests this node serves: the
	// owner of the limit, which every node asks before sending, stops all.
	q.tellGlobal = func(wait time.Duration) {
		addr := m.calculateRoute(botHash)
		if addr == "" {
			m.clusterGlobalRateLimiter.LockFor(botHash, q.botLimit, wait)
			return
		}
		go func() {
			if err := m.clusterGlobalRateLimiter.FireGlobalLock(addr, botHash, q.botLimit, wait); err != nil {
				logger.WithField("function", "FireGlobalLock").Warn(err)
			}
		}()
	}
	// Identifying the bot cost a request the limit never saw: the first
	// request out spends it too.
	var owed atomic.Bool
	owed.Store(q.user != nil)
	first := func(ctx context.Context, try bool) (time.Duration, error) {
		if !owed.CompareAndSwap(true, false) {
			return 0, nil
		}
		wait, err := spend(ctx, noReserve, try)
		if err != nil || wait > 0 {
			owed.Store(true) // still to pay
		}
		return wait, err
	}
	q.takeGlobal = func(ctx context.Context, reserve int) error {
		if _, err := first(ctx, false); err != nil {
			return err
		}
		_, err := spend(ctx, reserve, false)
		return err
	}
	q.tryGlobal = func(ctx context.Context, reserve int) (time.Duration, error) {
		if wait, err := first(ctx, true); err != nil || wait > 0 {
			return wait, err
		}
		return spend(ctx, reserve, true)
	}
	q.tryGlobalHere = func(ctx context.Context, reserve int) bool {
		if m.calculateRoute(botHash) != "" {
			return false
		}
		wait, err := q.tryGlobal(ctx, reserve)
		return err == nil && wait == 0
	}
}

// identification is a queue being created, which the requests that came for it
// meanwhile wait for.
type identification struct {
	done chan struct{}
	q    *RequestQueue
	err  error
}

// getOrCreateBotQueue returns the queue of a token. Creating one asks Discord
// who the bot is, without the manager's lock: held meanwhile, it stopped every
// other bot for as long as Discord took to answer.
func (m *QueueManager) getOrCreateBotQueue(token string) (*RequestQueue, error) {
	m.RLock()
	q, ok := m.queues[token]
	m.RUnlock()
	if ok {
		return q, nil
	}

	if m.refused.has(token, time.Now()) {
		return nil, errInvalidToken
	}

	m.Lock()
	// Check if it wasn't created while we didn't hold the lock
	if q, ok = m.queues[token]; ok {
		m.Unlock()
		return q, nil
	}
	pending, ok := m.identifying[token]
	if ok {
		m.Unlock()
		<-pending.done
		return pending.q, pending.err
	}
	pending = &identification{done: make(chan struct{}), err: errors.New("identification failed")}
	if m.identifying == nil {
		m.identifying = make(map[string]*identification)
	}
	m.identifying[token] = pending
	m.Unlock()

	defer func() {
		m.Lock()
		if pending.err == nil {
			m.queues[token] = pending.q
		} else if errors.Is(pending.err, errInvalidToken) {
			m.refused.add(token, time.Now())
		}
		delete(m.identifying, token)
		m.Unlock()
		close(pending.done)
	}()
	pending.q, pending.err = NewRequestQueue(ProcessRequest, token, m.bufferSize)
	if pending.err == nil {
		m.bindGlobal(pending.q)
	}
	return pending.q, pending.err
}

func (m *QueueManager) getOrCreateBearerQueue(token string) (*RequestQueue, error) {
	m.bearerMu.RLock()
	q, ok := m.bearerQueues.Get(token)
	m.bearerMu.RUnlock()

	if !ok {
		m.bearerMu.Lock()
		defer m.bearerMu.Unlock()
		// Check if it wasn't created while we didn't hold the lock
		q, ok = m.bearerQueues.Get(token)
		if !ok {
			var err error
			q, err = NewRequestQueue(ProcessRequest, token, 5)

			if err != nil {
				return nil, err
			}
			m.bindGlobal(q.(*RequestQueue))

			m.bearerQueues.Add(token, q)
		}
	}

	return q.(*RequestQueue), nil
}

func (m *QueueManager) DiscordRequestHandler(resp http.ResponseWriter, req *http.Request) {
	reqStart := time.Now()
	metricsPath := GetMetricsPath(req.URL.Path)
	open := ConnectionsOpen.WithLabelValues(req.Method, metricsPath)
	open.Inc()
	defer open.Dec()

	token := req.Header.Get("Authorization")
	routingHash, path, queueType := m.GetRequestRoutingInfo(req, token)

	m.fulfillRequest(&resp, req, queueType, path, routingHash, token, reqStart)
}

// GetRequestRoutingInfo gives the hash that picks the node a request belongs
// to in a cluster, the same whichever node works it out, and the name of the
// queue it runs in there.
func (m *QueueManager) GetRequestRoutingInfo(req *http.Request, token string) (routingHash uint64, path string, queueType QueueType) {
	path = GetOptimisticBucketPath(req.URL.Path, req.Method)
	// Before the routing hash: a request set apart by a sublimit lands in its
	// own queue, on whichever node owns it.
	path = sublimitPath(req, path)
	path = interactionQueuePath(req, path)
	// What this node learned of buckets names the queue, not the node that
	// owns it: the others may not have learned it.
	routingHash = HashCRC64(familyQueuePath(req, path))
	path = bucketQueuePath(req, path)
	queueType = NoAuth

	switch {
	case HasAuthPrefix(token, "Bearer"):
		queueType = Bearer
		routingHash = HashCRC64(token)
	case token != "" && !HasAuthPrefix(token, "Basic"):
		queueType = Bot
	}
	return
}

func (m *QueueManager) fulfillRequest(resp *http.ResponseWriter, req *http.Request, queueType QueueType, path string, pathHash uint64, token string, reqStart time.Time) {
	logEntry := logger.WithField("clientIp", req.RemoteAddr)
	forwdFor := req.Header.Get("X-Forwarded-For")
	if forwdFor != "" {
		logEntry = logEntry.WithField("forwardedFor", forwdFor)
	}
	// Refused here, before the request is relayed or queued; the queue reads
	// it again when the request goes out.
	_, err := parseReserve(req.Header)
	if err == nil {
		_, err = parseMaxWait(req.Header)
	}
	if err != nil {
		(*resp).Header().Set("content-type", "application/json")
		(*resp).WriteHeader(400)
		(*resp).Write([]byte(`{"message": "` + err.Error() + `", "code": 0}`))
		return
	}
	bufferBody(req)
	routeTo := m.calculateRoute(pathHash)

	routeToHeader := req.Header.Get("Nirn-Routed-To")
	req.Header.Del("Nirn-Routed-To")

	if routeToHeader != "" {
		RequestsRoutedRecv.Inc()
	}

	if routeTo != "" && routeToHeader == "" && m.relay(resp, req, pathHash, routeTo, logEntry) {
		return
	}

	var q *RequestQueue
	if queueType == Bearer {
		q, err = m.getOrCreateBearerQueue(token)
	} else {
		q, err = m.getOrCreateBotQueue(token)
	}

	if err != nil {
		if errors.Is(err, errInvalidToken) {
			write401(*resp)
			logEntry.WithFields(logrus.Fields{"function": "getOrCreateQueue", "queueType": queueType}).Warn(err)
		} else if strings.HasPrefix(err.Error(), "429") {
			Generate429(resp)
			logEntry.WithFields(logrus.Fields{"function": "getOrCreateQueue", "queueType": queueType}).Warn(err)
		} else {
			(*resp).WriteHeader(500)
			(*resp).Write([]byte(err.Error()))
			ErrorCounter.Inc()
			logEntry.WithFields(logrus.Fields{"function": "getOrCreateQueue", "queueType": queueType}).Error(err)
		}
		return
	}

	err = q.Queue(req, resp, path)
	if err != nil {
		log := logEntry.WithField("function", "Queue")
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			log.WithField("waitedFor", time.Since(reqStart)).Warn(err)
		} else {
			log.Error(err)
		}
	}
}

// relay sends the request to the node that owns its bucket and copies the
// answer back. A peer that refuses the connection is set aside and the next
// owner tried; relay returns false once that owner is this node, for the
// request to be served here.
func (m *QueueManager) relay(resp *http.ResponseWriter, req *http.Request, pathHash uint64, routeTo string, logEntry *logrus.Entry) bool {
	body := &relayBody{ReadCloser: req.Body}
	if req.Body != nil && req.Body != http.NoBody {
		req.Body = body
	}
	ctx, cancel := context.WithCancel(req.Context())
	defer cancel()
	if m.relays != nil {
		defer context.AfterFunc(m.relays, cancel)()
	}
	for routeTo != "" {
		res, err := m.routeRequest(ctx, routeTo, req)
		if err == nil {
			err = CopyResponseToResponseWriter(res, resp)
			if err != nil {
				logEntry.WithField("function", "CopyResponseToResponseWriter").Error(err)
			}
			return true
		}
		if isDialError(err) && !body.started {
			m.setAside(routeTo, logEntry)
			routeTo = m.calculateRoute(pathHash)
			continue
		}
		logEntry = logEntry.WithField("function", "routeRequest")
		if !errors.Is(err, context.Canceled) {
			logEntry.Error(err)
		} else {
			logEntry.Warn(err)
		}
		// if it's a context canceled on the client it won't get the 429 anyway, if it's within the cluster we should retry
		Generate429(resp)
		return true
	}
	if body.ReadCloser != nil && req.Body == body {
		req.Body = body.ReadCloser
	}
	return false
}

func (m *QueueManager) HandleGlobal(w http.ResponseWriter, r *http.Request) {
	if m.cluster == nil {
		// Only other nodes have a use for it.
		w.WriteHeader(404)
		return
	}
	botHashStr := r.Header.Get("bot-hash")
	botLimitStr := r.Header.Get("bot-limit")

	botHash, err := strconv.ParseUint(botHashStr, 10, 64)
	if err != nil {
		w.WriteHeader(400)
		return
	}

	botLimit, err := strconv.ParseUint(botLimitStr, 10, 64)
	if err != nil {
		w.WriteHeader(400)
		return
	}

	reserve, err := parseReserve(r.Header)
	if err != nil {
		w.WriteHeader(400)
		return
	}

	if raw := r.Header.Get(globalLockHeader); raw != "" {
		ms, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || ms < 0 {
			w.WriteHeader(400)
			return
		}
		m.clusterGlobalRateLimiter.LockFor(botHash, uint(botLimit), time.Duration(ms)*time.Millisecond)
		return
	}
	if r.Header.Get(globalTryHeader) != "" {
		if wait := m.clusterGlobalRateLimiter.Try(botHash, uint(botLimit), reserve); wait > 0 {
			// Rounded up: a millisecond short, the next try would fail again.
			w.Header().Set(globalWaitHeader, strconv.FormatInt(wait.Milliseconds()+1, 10))
		}
	} else if m.clusterGlobalRateLimiter.Take(r.Context(), botHash, uint(botLimit), reserve) != nil {
		// The node that asked is gone, and nothing was spent for it.
		return
	}
	logger.Trace("Returned OK for global request")
}

// CreateMux serves the proxy's own routes and passes on all others. Not a
// ServeMux: it answers a path that starts with a double slash, as a base URL
// ending in one makes, with a redirect that turns a POST into a GET.
func (m *QueueManager) CreateMux() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "//") {
			r.URL.Path = "/" + strings.TrimLeft(r.URL.Path, "/")
			if r.URL.RawPath != "" {
				r.URL.RawPath = "/" + strings.TrimLeft(r.URL.RawPath, "/")
			}
		}
		switch r.URL.Path {
		case "/nirn/global":
			m.HandleGlobal(w, r)
		case "/nirn/healthz":
			w.WriteHeader(200)
		default:
			m.DiscordRequestHandler(w, r)
		}
	})
}
