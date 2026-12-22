package lib

import (
	"net/http/httptest"
	"testing"
)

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
