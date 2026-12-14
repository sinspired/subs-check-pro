package platform

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestFetchCFTrace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/cdn-cgi/trace" {
			t.Fatalf("unexpected path: %s", r.URL.Path)
		}
		_, _ = w.Write([]byte("fl=abc\nloc=JP\nip=192.0.2.1\n"))
	}))
	defer server.Close()

	loc, ip := FetchCFTrace(server.Client(), context.Background(), server.URL)
	if loc != "JP" || ip != "192.0.2.1" {
		t.Fatalf("FetchCFTrace() = (%q, %q), want (JP, 192.0.2.1)", loc, ip)
	}
}
