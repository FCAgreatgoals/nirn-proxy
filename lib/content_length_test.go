package lib

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Discord is told the size of a body the client announced.
func TestContentLengthIsForwarded(t *testing.T) {
	var length int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		length = r.ContentLength
		w.WriteHeader(204)
	}))
	defer srv.Close()
	pointAt(t, srv)
	front := httptest.NewServer(NewQueueManager(16, 16).CreateMux())
	defer front.Close()
	req, _ := http.NewRequest("POST", front.URL+"/api/v10/webhooks/203039963636301824/x", &onlyReader{n: 5000})
	req.ContentLength = 5000
	if _, err := http.DefaultClient.Do(req); err != nil {
		t.Fatal(err)
	}
	if length != 5000 {
		t.Errorf("Discord was announced %d bytes, want 5000", length)
	}
}

type onlyReader struct{ n int }

func (r *onlyReader) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	k := min(len(p), r.n)
	for i := range p[:k] {
		p[i] = 'a'
	}
	r.n -= k
	return k, nil
}
