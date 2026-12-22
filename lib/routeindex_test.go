package lib

import (
	"regexp"
	"strings"
	"testing"

	"github.com/FCAgreatgoals/bucketmap/routes"
)

// The index finds what routes.Match does, major parameter included, for every
// route under every method and for paths that are none.
func TestMatchRouteAgreesWithBucketmap(t *testing.T) {
	all, err := routes.All()
	if err != nil {
		t.Fatal(err)
	}
	param := regexp.MustCompile(`\{[^}]+\}`)
	paths := []string{"", "/", "//", "/api", "/api/", "/api/v10", "/api/v10/", "/api/vx/users/@me", "/api/users/@me?a=/b", "/channels", "/channels//messages",
		"/api/v10//channels/1", "/users/@me/", strings.Repeat("/a", maxSegments+4)}
	for _, r := range all {
		if n := strings.Count(r.Path, "/"); n >= maxSegments {
			t.Errorf("%s has %d segments", r.Path, n)
		}
		n := 0
		filled := param.ReplaceAllStringFunc(r.Path, func(string) string { n++; return "20303996363630182" + string(rune('0'+n)) })
		paths = append(paths, filled, "/api/v10"+filled+"?limit=5", "/api"+filled+"/", r.Path, filled+"/more", param.ReplaceAllString(r.Path, "@me"), param.ReplaceAllString(r.Path, ""))
	}
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "get"} {
		for _, path := range paths {
			want, ok := routes.Match(method, path)
			got, major := matchRoute(method, path)
			if ok != (got != nil) || ok && (got.Path != want.Path || got.key != method+" "+want.Path || major != want.MajorValue(path)) {
				t.Fatalf("%s %s: %v %q, want %v %s %q", method, path, got, major, ok, want.Path, want.MajorValue(path))
			}
		}
	}
}
