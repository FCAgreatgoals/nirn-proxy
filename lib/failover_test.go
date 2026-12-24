package lib

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/memberlist"
)

// A peer set aside loses its buckets to the next highest scoring node, which
// is the one hrwOwner gives once the peer has left, and gets them back once
// the time is up.
func TestSetAsidePeerHandsItsBucketsToTheNextOwner(t *testing.T) {
	members := []string{"nirn-a", "nirn-b", "nirn-c"}
	address := map[string]string{"nirn-a": "10.0.0.1:8080", "nirn-b": "10.0.0.2:8080", "nirn-c": "10.0.0.3:8080"}
	var aside asidePeers
	now := time.Now()
	aside.set("10.0.0.2:8080", now)

	for _, k := range keys(3000) {
		got := hrwOwner(k, aside.filter(members, address, now))
		if want := hrwOwner(k, []string{"nirn-a", "nirn-c"}); got != want {
			t.Fatalf("bucket %d went to %s, want %s", k, got, want)
		}
	}
	if kept := aside.filter(members, address, now.Add(setAsideFor+time.Second)); len(kept) != 3 {
		t.Errorf("after the delay %v are tried, want all three", kept)
	}
	aside.clear("10.0.0.2:8080")
	if kept := aside.filter(members, address, now); len(kept) != 3 {
		t.Errorf("after a relay connected %v are tried, want all three", kept)
	}
}

// A refused connection is told apart from a failure once the request is sent,
// and the body of a relay that never connected can be sent again.
func TestRefusedRelayCanBeSentAgain(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	l.Close()

	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
	}))
	defer srv.Close()

	body := &relayBody{ReadCloser: io.NopCloser(strings.NewReader(`{"content":"hi"}`))}
	req, _ := http.NewRequest("POST", "http://"+closed+"/api/v10/channels/1/messages", body)
	if _, err := http.DefaultClient.Do(req); !isDialError(err) {
		t.Fatalf("refused connection not told apart: %v", err)
	}
	if body.started {
		t.Fatal("body read before the connection was made")
	}

	req, _ = http.NewRequest("POST", srv.URL+"/api/v10/channels/1/messages", body)
	if _, err := http.DefaultClient.Do(req); err != nil || isDialError(err) {
		t.Fatal(err)
	}
	if got != `{"content":"hi"}` {
		t.Errorf("peer received %q", got)
	}
}

// A peer whose address nothing answers on is given up in seconds: the
// connection attempt hangs, nothing refuses it.
func TestUnreachablePeerIsGivenUpQuickly(t *testing.T) {
	tr := createTransport("", false, 50*time.Millisecond)
	tr.Proxy = nil
	req, _ := http.NewRequest("GET", "http://192.0.2.1:8080/", nil) // TEST-NET-1, routed nowhere
	start := time.Now()
	_, err := (&http.Client{Transport: tr}).Do(req)
	if !isDialError(err) {
		t.Fatalf("not told apart from a failure once sent: %v", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Errorf("gave up after %v", took)
	}
	if peerDialTimeout > 2*time.Second {
		t.Errorf("peers are given %v to connect", peerDialTimeout)
	}
}

// A peer that keeps failing is tried less and less often, joining again does
// not bring it back, and a relay that connects does.
func TestUnreachablePeerStaysAsideLongerEachTime(t *testing.T) {
	const addr = "10.0.0.2:8080"
	var peers asidePeers
	now := time.Now()
	for i, want := range []time.Duration{10, 20, 40, 80, 120, 120} {
		if got := peers.set(addr, now); got != want*time.Second {
			t.Errorf("failure %d sets the peer aside for %v, want %v", i+1, got, want*time.Second)
		}
		// A relay that was waiting on it too is not another failure.
		if got := peers.set(addr, now.Add(time.Second)); got != (want-1)*time.Second {
			t.Errorf("failure %d: a second relay moved the delay to %v", i+1, got)
		}
		now = now.Add(want * time.Second)
	}

	m := clusterOf(t, 2)[0]
	members, address := m.orderedClusterMembers, m.nameToAddressMap // joining reindexes them
	other := address["node-1"]
	m.aside.set(other, time.Now())
	host, port, _ := net.SplitHostPort(other)
	m.onNodeJoin(&memberlist.Node{Name: "node-1", Addr: net.ParseIP(host), Meta: []byte(port)})
	if kept := m.aside.filter(members, address, time.Now()); len(kept) != 1 {
		t.Errorf("after joining again %v are tried, want the peer still aside", kept)
	}
	res, err := m.routeRequest(context.Background(), other, httptest.NewRequest("GET", "/nirn/healthz", nil))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if kept := m.aside.filter(members, address, time.Now()); len(kept) != 2 {
		t.Errorf("after a relay connected %v are tried, want both", kept)
	}
}
