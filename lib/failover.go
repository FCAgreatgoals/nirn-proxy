package lib

import (
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/memberlist"
	"github.com/sirupsen/logrus"
)

// A peer that cannot be connected to is down, restarting, or advertises an
// address the others cannot reach. memberlist takes seconds to declare it
// gone, and until then every request whose bucket it owns fails, and so does
// every request of a bot whose global limit it holds. The node that meets the
// failure sets the peer aside at once and goes to the next highest scoring
// node. Every node that meets it lands on the same one, so a bucket keeps a
// single owner.

// setAsideFor is how long an unreachable peer stays aside the first time. Each
// failure to connect after that doubles it, up to setAsideMax, until a relay
// connects. Joining again does not bring it back sooner: a node with a wrong
// advertised address is declared gone and joins again about every 30 seconds.
const (
	setAsideFor = 10 * time.Second
	setAsideMax = 2 * time.Minute
)

type aside struct {
	until time.Time // when the peer is tried again
	wait  time.Duration
}

type asidePeers struct {
	mu    sync.Mutex
	peers map[string]aside // by proxy address
}

// set puts a peer aside, and says for how long. The relays that were already
// waiting on it when it was set aside count for the same failure.
func (a *asidePeers) set(addr string, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.peers == nil {
		a.peers = map[string]aside{}
	}
	p, known := a.peers[addr]
	switch {
	case !known:
		p.wait = setAsideFor
	case now.Before(p.until):
		return p.until.Sub(now)
	default:
		p.wait = min(2*p.wait, setAsideMax)
	}
	p.until = now.Add(p.wait)
	a.peers[addr] = p
	return p.wait
}

// clear forgets the failures of a peer a relay reached.
func (a *asidePeers) clear(addr string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.peers, addr)
}

// filter drops from members those whose address is aside.
func (a *asidePeers) filter(members []string, address map[string]string, now time.Time) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.peers) == 0 {
		return members
	}
	kept := make([]string, 0, len(members))
	for _, name := range members {
		if p, ok := a.peers[address[name]]; ok && now.Before(p.until) {
			continue
		}
		kept = append(kept, name)
	}
	return kept
}

// isDialError says whether a request never reached its peer.
func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func (m *QueueManager) setAside(addr string, logEntry *logrus.Entry) {
	wait := m.aside.set(addr, time.Now())
	logEntry.WithFields(logrus.Fields{"peer": addr, "for": wait}).Warn("Could not connect to peer, setting it aside")
}

func nodeProxyAddr(node *memberlist.Node) string {
	return net.JoinHostPort(node.Addr.String(), string(node.Meta))
}

// relayBody lets a relay that never reached its peer be sent again: the
// transport closes a request's body even when it could not connect, and reads
// nothing of it before it has.
type relayBody struct {
	io.ReadCloser
	started bool
}

func (b *relayBody) Read(p []byte) (int, error) {
	b.started = true
	return b.ReadCloser.Read(p)
}

func (b *relayBody) Close() error { return nil }
