package lib

import (
	"net/http"
	"strings"
	"sync"
)

// One bucket and one value of the major parameter make one counter, whatever
// the route: that is how Discord counts, and what runs of bucketmap against it
// showed on every pair of routes answering with one X-RateLimit-Bucket
// (github.com/FCAgreatgoals/bucketmap). A channel's edit with its permission
// overwrites, every route of a webhook token, a command's global and guild
// edits: eighteen such families were found.
//
// Upstream keyed a queue by its own reading of the path and only logged
// X-RateLimit-Bucket, so two routes of one bucket sent into it from two
// queues side by side: an anti-raid lockdown rewriting a channel's
// permissions and then editing it is exactly that.
//
// A queue is now named after the bucket once Discord has answered the route
// with it, per value of the major parameter. Before that answer, the route
// takes the family bucketmap's index gives it, the same on every node of a
// cluster, so that routing stays consistent from the first request; a bucket
// learned later maps onto that family's queue when they are the same.

// bucketKeys remembers, for each route, the bucket Discord answered it with,
// and for each bucket, the queue it runs in.
type bucketKeys struct {
	mu      sync.RWMutex
	ofRoute map[string]string // "METHOD /template" -> X-RateLimit-Bucket
	queueOf map[string]string // X-RateLimit-Bucket -> queue name
}

var learnedBuckets = &bucketKeys{ofRoute: map[string]string{}, queueOf: map[string]string{}}

// bucketQueuePath returns the queue a request belongs to once shared buckets
// are accounted for, or path unchanged.
func bucketQueuePath(req *http.Request, path string) string {
	if keepsOwnQueue(path) {
		return path
	}
	route, major := matchRoute(req.Method, req.URL.Path)
	if route == nil {
		return path
	}
	learnedBuckets.mu.RLock()
	name := learnedBuckets.queueOf[learnedBuckets.ofRoute[route.key]]
	learnedBuckets.mu.RUnlock()
	if name == "" {
		return familyQueuePath(req, path)
	}
	return bucketQueueName(name, major)
}

const bucketQueuePrefix = "/!bucket/"

func bucketQueueName(name, major string) string {
	return bucketQueuePrefix + name + "/" + major
}

// familyQueuePath is bucketQueuePath with nothing learned: what the index
// alone says, the same on every node.
func familyQueuePath(req *http.Request, path string) string {
	if keepsOwnQueue(path) {
		return path
	}
	route, major := matchRoute(req.Method, req.URL.Path)
	if route == nil || route.Family == "" {
		return path
	}
	return bucketQueueName("family/"+route.Family, major)
}

// keepsOwnQueue says whether a path has a queue of its own that a learned
// bucket must not take over.
//
// Reactions are already one queue per channel, and renames are set apart on
// purpose, behind their sublimit, as are deletes of old and fresh messages:
// one route, but not one limit. An interaction's callback is answered once,
// within three seconds, and its route has no major parameter: named after its
// bucket, every click on the bot would wait for the one before it.
func keepsOwnQueue(path string) bool {
	return strings.Contains(path, "/reactions/") || strings.HasSuffix(path, renameSuffix) ||
		strings.HasSuffix(path, oldMessageSuffix) || strings.HasSuffix(path, freshMessageSuffix) ||
		(strings.HasPrefix(path, "/"+MajorInteractions+"/") && strings.HasSuffix(path, "/callback"))
}

// learnBucket records the bucket Discord answered a route with, for a request
// that ran in the queue path. One in a queue of its own teaches nothing: its
// route stands for other requests too, which its bucket may not cover. before
// is called with the name of the queue the route is about to run in.
func learnBucket(req *http.Request, path string, header http.Header, before func(name string)) {
	bucket := header.Get("X-Ratelimit-Bucket")
	if bucket == "" || keepsOwnQueue(path) {
		return
	}
	route, major := matchRoute(req.Method, req.URL.Path)
	if route == nil {
		return
	}
	// Nearly always, it is known and the request ran where it says.
	learnedBuckets.mu.RLock()
	known := learnedBuckets.ofRoute[route.key] == bucket && bucketQueueName(learnedBuckets.queueOf[bucket], major) == path
	learnedBuckets.mu.RUnlock()
	if known {
		return
	}
	learnedBuckets.mu.Lock()
	defer learnedBuckets.mu.Unlock()
	name := learnedBuckets.queueOf[bucket]
	if name == "" {
		// A bucket first met on a route of a known family runs in that
		// family's queue, so that requests already queued under the family
		// and those that follow meet in one place.
		name = bucket
		if route.Family != "" {
			name = "family/" + route.Family
		}
	}
	before(bucketQueueName(name, major))
	learnedBuckets.queueOf[bucket] = name
	learnedBuckets.ofRoute[route.key] = bucket
}
