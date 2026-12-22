package lib

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A client that accepts compressed answers changes nothing to what the proxy
// reads in a refusal: Discord only writes how long a shared one lasts in the
// body.
func TestCompressedRefusalIsRead(t *testing.T) {
	var asked string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Header.Get("Accept-Encoding")
		h := w.Header()
		h.Set("Retry-After", "1")
		h.Set("X-RateLimit-Scope", "shared")
		if strings.Contains(asked, "gzip") {
			h.Set("Content-Encoding", "gzip")
			w.WriteHeader(429)
			z := gzip.NewWriter(w)
			io.WriteString(z, `{"retry_after":899}`)
			z.Close()
			return
		}
		w.WriteHeader(429)
		io.WriteString(w, `{"retry_after":899}`)
	}))
	defer srv.Close()
	pointAt(t, srv)
	req := httptest.NewRequest("POST", "/api/v10/guilds/203039963636301824/prune", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate, br")
	var res http.ResponseWriter = httptest.NewRecorder()
	resp, err := ProcessRequest(t.Context(), &QueueItem{Req: req, Res: &res})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(asked, "br") || strings.Contains(asked, "deflate") {
		t.Errorf("asked Discord for %q, which the proxy cannot read", asked)
	}
	if wait := refusalWait(resp); wait != 899*time.Second {
		t.Errorf("reads a wait of %v", wait)
	}
}
