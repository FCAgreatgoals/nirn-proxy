package lib

import (
	"context"
	"errors"
	"github.com/sirupsen/logrus"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type ClusterGlobalRateLimiter struct {
	sync.RWMutex
	globalBucketsMap map[uint64]*globalWindow
}

func NewClusterGlobalRateLimiter() *ClusterGlobalRateLimiter {
	return &ClusterGlobalRateLimiter{
		globalBucketsMap: make(map[uint64]*globalWindow),
	}
}

// Take spends one request of the bot's global limit, waiting while there is
// none to spend, or none the reserve allows. It gives up with ctx, having
// spent nothing.
func (c *ClusterGlobalRateLimiter) Take(ctx context.Context, botHash uint64, botLimit uint, reserve int) error {
	return c.getOrCreate(botHash, botLimit).wait(ctx, reserve)
}

// Try spends one request of the bot's global limit if the reserve allows it,
// and otherwise says how long to wait before trying again.
func (c *ClusterGlobalRateLimiter) Try(botHash uint64, botLimit uint, reserve int) time.Duration {
	return c.getOrCreate(botHash, botLimit).try(reserve)
}

// LockFor holds the bot's global limit shut for as long as a global 429 asked.
func (c *ClusterGlobalRateLimiter) LockFor(botHash uint64, botLimit uint, wait time.Duration) {
	c.getOrCreate(botHash, botLimit).lock(time.Now().Add(wait))
}

func (g *globalWindow) wait(ctx context.Context, reserve int) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, wait := g.take(reserve, time.Now())
		if ok {
			return nil
		}
		logger.WithFields(logrus.Fields{
			"waitTime": wait,
		}).Trace("Failed to grab global token, sleeping for a bit")
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (g *globalWindow) try(reserve int) time.Duration {
	ok, wait := g.take(reserve, time.Now())
	if ok {
		return 0
	}
	return max(wait, time.Millisecond)
}

func (c *ClusterGlobalRateLimiter) getOrCreate(botHash uint64, botLimit uint) *globalWindow {
	c.RLock()
	b, ok := c.globalBucketsMap[botHash]
	c.RUnlock()
	if ok {
		return b
	}
	c.Lock()
	defer c.Unlock()
	// Check if it wasn't created while we didnt hold the exclusive lock
	if b, ok = c.globalBucketsMap[botHash]; ok {
		return b
	}
	b = newGlobalWindow(botLimit, time.Second+globalWindowMargin)
	c.globalBucketsMap[botHash] = b
	return b
}

// Between nodes, tryHeader asks the owner of a global limit not to wait, and
// waitHeader is its answer when the reserve does not allow the request yet.
const (
	globalTryHeader  = "nirn-global-try"
	globalWaitHeader = "nirn-global-wait-ms"
	// globalLockHeader tells the owner of a global 429, and for how long.
	globalLockHeader = "nirn-global-lock-ms"
)

// globalTryTimeout bounds a try: its bucket waits for the answer.
const globalTryTimeout = 5 * time.Second

// FireGlobalRequest spends one request of a global limit another node owns.
// With try set it does not wait there, and returns how long to.
func (c *ClusterGlobalRateLimiter) FireGlobalRequest(ctx context.Context, addr string, botHash uint64, botLimit uint, reserve int, try bool) (time.Duration, error) {
	if try {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, globalTryTimeout)
		defer cancel()
	}
	globalReq, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/nirn/global", nil)
	if err != nil {
		return 0, err
	}

	globalReq.Header.Set("bot-hash", strconv.FormatUint(botHash, 10))
	globalReq.Header.Set("bot-limit", strconv.FormatUint(uint64(botLimit), 10))
	if reserve != noReserve {
		// The node that owns the bot's global limit applies the reserve.
		globalReq.Header.Set(reserveHeader, strconv.Itoa(reserve))
	}
	if try {
		globalReq.Header.Set(globalTryHeader, "true")
	}

	// The node handling the request will only return if we grabbed a token or an error was thrown
	peer := http.Client{Transport: peerClient.Transport, Timeout: client.Timeout}
	resp, err := peer.Do(globalReq)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	logger.Trace("Got go-ahead for global")

	if resp.StatusCode != 200 {
		return 0, errors.New("global request failed with status " + resp.Status)
	}
	if ms, err := strconv.ParseInt(resp.Header.Get(globalWaitHeader), 10, 64); err == nil && ms > 0 {
		return time.Duration(ms) * time.Millisecond, nil
	}
	return 0, nil
}

// FireGlobalLock tells the node that owns a global limit that Discord refused
// the bot globally: it lets none of the nodes' requests go meanwhile.
func (c *ClusterGlobalRateLimiter) FireGlobalLock(addr string, botHash uint64, botLimit uint, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), globalTryTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/nirn/global", nil)
	if err != nil {
		return err
	}
	req.Header.Set("bot-hash", strconv.FormatUint(botHash, 10))
	req.Header.Set("bot-limit", strconv.FormatUint(uint64(botLimit), 10))
	req.Header.Set(globalLockHeader, strconv.FormatInt(wait.Milliseconds()+1, 10))
	resp, err := peerClient.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
