package lib

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A header Discord repeats reaches the client with all its values.
func TestRepeatedResponseHeadersAreKept(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		w.WriteHeader(204)
	}))
	defer srv.Close()
	pointAt(t, srv)
	front := httptest.NewServer(NewQueueManager(16, 16).CreateMux())
	defer front.Close()
	resp, err := http.Get(front.URL + "/api/v10/gateway")
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Header.Values("Set-Cookie"); len(got) != 2 {
		t.Errorf("Set-Cookie %q", got)
	}
}
