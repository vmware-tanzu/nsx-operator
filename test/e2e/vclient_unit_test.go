package e2e

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	nsxutil "github.com/vmware-tanzu/nsx-operator/pkg/nsx/util"
)

type trackedVCResponseBody struct {
	io.Reader
	closed bool
}

func (b *trackedVCResponseBody) Close() error {
	b.closed = true
	return nil
}

func TestVCResponseClosesBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		decode bool
		fail   bool
	}{
		{name: "write", status: http.StatusCreated, body: `{}`},
		{name: "no content", status: http.StatusNoContent},
		{name: "read", status: http.StatusOK, body: `{"value":"ok"}`, decode: true},
		{name: "invalid JSON", status: http.StatusOK, body: `{`, decode: true, fail: true},
		{name: "bad request", status: http.StatusBadRequest, body: `{"error":"invalid namespace configuration"}`, fail: true},
		{name: "not found", status: http.StatusNotFound, body: `{}`, fail: true},
		{name: "unavailable", status: http.StatusServiceUnavailable, body: `unavailable`, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedVCResponseBody{Reader: strings.NewReader(tc.body)}
			response := &http.Response{StatusCode: tc.status, Body: body}
			var target interface{}
			if tc.decode {
				target = &map[string]string{}
			}
			status, err := handleHTTPResponse(response, target)
			if status != tc.status || (err != nil) != tc.fail {
				t.Fatalf("status=%d, error=%v", status, err)
			}
			if !body.closed {
				t.Fatal("response body was not closed")
			}
			if remaining, _ := io.ReadAll(body); len(remaining) != 0 {
				t.Fatal("response body was not drained")
			}
			if tc.status == http.StatusBadRequest &&
				(!errors.Is(err, nsxutil.HttpBadRequest) || !strings.Contains(err.Error(), "invalid namespace configuration")) {
				t.Fatalf("API details or error identity lost: %v", err)
			}
			if tc.status == http.StatusNotFound && !errors.Is(err, nsxutil.HttpNotFoundError) {
				t.Fatalf("not-found identity lost: %v", err)
			}
		})
	}
}
