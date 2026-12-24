package lib

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/ioutil"
	"net/http"
	"strings"
)

// withQuery puts a path and its query back together.
func withQuery(path, query string) string {
	if query == "" {
		return path
	}
	return path + "?" + query
}

// dropHopByHop removes the headers that speak of one connection, not of the
// message: the connection on the other side of the proxy is another one.
func dropHopByHop(h http.Header) {
	for _, names := range h["Connection"] {
		for _, name := range strings.Split(names, ",") {
			h.Del(strings.TrimSpace(name))
		}
	}
	for _, name := range []string{"Connection", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"} {
		delete(h, name)
	}
}

// bufferBody reads a request's body ahead, up to maxSublimitPeek. net/http
// only sees a client leave once the body is read: left unread while the
// request waits, one given up on, and likely sent again, went to Discord all
// the same. A larger body, that of attached files, is left alone.
func bufferBody(req *http.Request) {
	if req.Body == nil || req.Body == http.NoBody || req.ContentLength > maxSublimitPeek {
		return
	}
	read, _ := io.ReadAll(io.LimitReader(req.Body, maxSublimitPeek+1))
	req.Body = peekedBody{io.MultiReader(bytes.NewReader(read), req.Body), req.Body}
}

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
		status := 500
		if errors.Is(err, context.DeadlineExceeded) {
			status = 408
		}
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(err.Error()))
		return err
	}

	dropHopByHop(resp.Header)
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
