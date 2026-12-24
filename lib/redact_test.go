package lib

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A webhook's token is a credential: no log line carries it, nor the error a
// failed request returns.
func TestWebhookTokensStayOutOfLogs(t *testing.T) {
	var out bytes.Buffer
	previous := logger.Out
	level := logger.GetLevel()
	logger.SetOutput(&out)
	logger.SetLevel(6)
	defer func() { logger.SetOutput(previous); logger.SetLevel(level) }()

	secret := strings.Repeat("s3cret", 12)
	path := "/api/v10/webhooks/203039963636301824/" + secret
	status := 429
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	}))
	pointAt(t, srv)
	NewQueueManager(16, 16).serve("POST", path, "")
	srv.Close() // refused from now on
	rec := NewQueueManager(16, 16).serve("POST", path+"/messages/@original", "")
	if out.Len() == 0 {
		t.Fatal("nothing was logged")
	}
	if strings.Contains(out.String(), secret) {
		t.Errorf("token logged:\n%s", out.String())
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("token in the answer: %s", rec.Body)
	}
}
