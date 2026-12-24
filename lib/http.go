package lib

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/ioutil"
	"net/http"
	"strings"
)

func copyHeader(dst, src http.Header) {
	dst["Date"] = nil
	dst["Content-Type"] = nil
	for k, vv := range src {
		if k != "Content-Length" {
			dst[strings.ToLower(k)] = vv
		}
	}
}

func CopyResponseToResponseWriter(resp *http.Response, respWriter *http.ResponseWriter) error {
	writer := *respWriter
	body, err := ioutil.ReadAll(resp.Body)
	_ = resp.Body.Close()
	// Leave the body readable: the queue still has to look at it once the
	// client has its copy, to tell an unknown webhook from a missing message.
	resp.Body = ioutil.NopCloser(bytes.NewReader(body))
	if err != nil {
		writer.WriteHeader(500)
		_, _ = writer.Write([]byte(err.Error()))
		return err
	}

	copyHeader(writer.Header(), resp.Header)
	writer.WriteHeader(resp.StatusCode)

	_, err = writer.Write(body)
	if err != nil {
		return err
	}
	return nil
}

// plainBody undoes the compression of an answer the proxy has to read, and
// returns raw as it is if it cannot.
func plainBody(header http.Header, raw []byte) []byte {
	if !strings.EqualFold(header.Get("Content-Encoding"), "gzip") {
		return raw
	}
	z, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return raw
	}
	plain, err := io.ReadAll(io.LimitReader(z, maxSublimitPeek))
	if err != nil {
		return raw
	}
	return plain
}

// readableEncoding limits the compression asked of Discord to what the proxy
// can read: how long a shared refusal lasts is only in its body.
func readableEncoding(header http.Header) {
	accepted := header.Get("Accept-Encoding")
	if accepted == "" {
		return
	}
	if strings.Contains(strings.ToLower(accepted), "gzip") {
		header.Set("Accept-Encoding", "gzip")
		return
	}
	header.Set("Accept-Encoding", "identity")
}
