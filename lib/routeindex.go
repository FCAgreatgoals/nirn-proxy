package lib

import (
	"strings"
	"sync"

	"github.com/FCAgreatgoals/bucketmap/routes"
)

// routes.Match splits every template of a method again at each call, and a
// request needs its route several times: that was half of what the proxy
// allocated. This is the same match over templates split once.

// indexedRoute is a route ready to be matched.
type indexedRoute struct {
	routes.Route
	key      string   // "METHOD /template"
	segments []string // of the template, "" for a parameter
	major    []int    // the segments that make the major parameter
}

// maxSegments is more than the longest template has.
const maxSegments = 16

type routeShape struct {
	method   string
	segments int
}

var routeIndex = sync.OnceValue(func() map[routeShape][]*indexedRoute {
	index := map[routeShape][]*indexedRoute{}
	all, err := routes.All()
	if err != nil {
		return index
	}
	for _, route := range all {
		r := &indexedRoute{Route: route, key: route.Method + " " + route.Path}
		r.segments = strings.Split(strings.Trim(route.Path, "/"), "/")
		for _, name := range strings.Split(route.Major, "+") {
			for i, segment := range r.segments {
				if segment == "{"+name+"}" {
					r.major = append(r.major, i)
				}
			}
		}
		for i, segment := range r.segments {
			if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
				r.segments[i] = ""
			}
		}
		shape := routeShape{route.Method, len(r.segments)}
		index[shape] = append(index[shape], r)
	}
	return index
})

// matchRoute finds the route of a request as routes.Match does, and the value
// of its major parameter: what separates one counter of its bucket from
// another. The route is nil when none matches.
func matchRoute(method, path string) (*indexedRoute, string) {
	var space [maxSegments]string
	parts := space[:0]
	for rest, more := strings.Trim(trimAPIPrefix(path), "/"), true; more; {
		if len(parts) == maxSegments {
			return nil, ""
		}
		var part string
		part, rest, more = strings.Cut(rest, "/")
		parts = append(parts, part)
	}
	var best *indexedRoute
	bestScore := -1
	for _, r := range routeIndex()[routeShape{method, len(parts)}] {
		if score := r.score(parts); score > bestScore {
			best, bestScore = r, score
		}
	}
	if best == nil {
		return nil, ""
	}
	switch len(best.major) {
	case 0:
		return best, ""
	case 1:
		return best, parts[best.major[0]]
	}
	values := make([]string, len(best.major))
	for i, at := range best.major {
		values[i] = parts[at]
	}
	return best, strings.Join(values, "/")
}

// score counts the literal segments a path shares with the template, so that
// /users/@me wins over /users/{user_id}, or is -1 when they do not match.
func (r *indexedRoute) score(parts []string) int {
	score := 0
	for i, segment := range r.segments {
		switch segment {
		case "":
		case parts[i]:
			score++
		default:
			return -1
		}
	}
	return score
}
