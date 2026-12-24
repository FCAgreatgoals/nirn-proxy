package lib

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// The path of a webhook or an interaction carries its token, which is all it
// takes to post through it. Logs and error messages name the route without it.

// redactPath replaces the tokens of a path, a queue's name included, by "!".
func redactPath(path string) string {
	path, _, _ = strings.Cut(path, "?")
	parts := strings.Split(path, "/")
	for i, part := range parts {
		afterID := i >= 2 && (parts[i-2] == MajorWebhooks || parts[i-2] == MajorInteractions)
		if afterID && !IsNumericInput(part) || len(part) >= 60 {
			parts[i] = "!"
		}
	}
	return strings.Join(parts, "/")
}

// redactURLError drops the URL net/http puts in its errors, keeping what they
// wrap.
func redactURLError(err error, path string) error {
	var wrapped *url.Error
	if !errors.As(err, &wrapped) {
		return err
	}
	return fmt.Errorf("%s %s: %w", wrapped.Op, redactPath(path), wrapped.Err)
}
