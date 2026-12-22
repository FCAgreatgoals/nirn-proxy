package lib

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

// clusterOf wires managers as the nodes of one cluster, each served over HTTP.
func clusterOf(t *testing.T, n int) []*QueueManager {
	t.Helper()
	nodes := make([]*QueueManager, n)
	names, addresses := []string{}, map[string]string{}
	for i := range nodes {
		nodes[i] = NewQueueManager(16, 16)
		srv := httptest.NewServer(nodes[i].CreateMux())
		t.Cleanup(srv.Close)
		name := "node-" + itoa(i)
		names = append(names, name)
		addresses[name] = srv.Listener.Addr().String()
		nodes[i].localNodeProxyListenAddr = addresses[name]
	}
	for _, m := range nodes {
		m.cluster = &memberlist.Memberlist{} // only told apart from none
		m.orderedClusterMembers, m.nameToAddressMap = names, addresses
	}
	if client == nil {
		client = http.DefaultClient
	}
	return nodes
}

// Learning a bucket, which each node does from the answers it happens to
// serve, does not change the node a route belongs to: two nodes would
// otherwise send into one bucket side by side.
func TestLearnedBucketDoesNotMoveARouteBetweenNodes(t *testing.T) {
	const path = "/api/v10/guilds/203039963636301824/vanity-url"
	req := httptest.NewRequest("GET", path, nil)
	m := &QueueManager{}
	before, _, _ := m.GetRequestRoutingInfo(req, "Bot test")
	answeredWith("GET", path, "test-cluster-bucket")
	after, name, _ := m.GetRequestRoutingInfo(req, "Bot test")
	if name != "/!bucket/test-cluster-bucket/203039963636301824" {
		t.Fatalf("bucket not learned: %q", name)
	}
	if before != after {
		t.Error("the route moved to another node once its bucket was learned here")
	}
}

// A global 429 met by one node stops the bot on all of them.
func TestGlobal429LocksTheBotOnEveryNode(t *testing.T) {
	nodes := clusterOf(t, 3)
	fake := &fakeDiscord{answer: func(*http.Request, []byte) (int, http.Header, string) {
		return 429, http.Header{"X-Ratelimit-Global": {"true"}, "Retry-After": {"1"}, "X-Ratelimit-Scope": {"global"}}, "{}"
	}}
	queues := make([]*RequestQueue, len(nodes))
	for i, m := range nodes {
		queues[i] = newTestQueue(fake)
		queues[i].user = &BotUserResponse{Id: "203039963636301824"}
		m.bindGlobal(queues[i])
	}
	queues[0].send(t, "GET", reserveRoute, "")
	time.Sleep(100 * time.Millisecond)
	for i := 1; i < len(queues); i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		done, _ := queues[i].queueHeld(ctx, reserveRoute, "0", "")
		<-done
		cancel()
	}
	if fake.count() != 1 {
		t.Errorf("%d requests reached Discord, want only the one refused", fake.count())
	}
}

// The endpoints nodes use between themselves do nothing outside a cluster.
func TestClusterEndpointsNeedACluster(t *testing.T) {
	m := NewQueueManager(16, 16)
	req := httptest.NewRequest("GET", "/nirn/global", nil)
	req.Header.Set("bot-hash", "1")
	req.Header.Set("bot-limit", "50")
	rec := httptest.NewRecorder()
	m.CreateMux().ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Errorf("status %d, want 404", rec.Code)
	}
	if n := len(m.clusterGlobalRateLimiter.globalBucketsMap); n != 0 {
		t.Errorf("%d windows created by an outsider", n)
	}
}
