package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

// The HTTP listener redirects to HTTPS with a 301, keeping the Host. When the
// HTTPS port is not 443, the Location includes the port
// (DESIGN.md "Architecture", HTTP row).
func TestRedirectHandler(t *testing.T) {
	tests := []struct {
		name       string
		httpsPort  int
		host       string
		target     string
		wantStatus int
		wantLoc    string
	}{
		{"the default port is not included", 443, "app1.localapp", "/", http.StatusMovedPermanently, "https://app1.localapp/"},
		{"the request port is not carried over", 443, "app1.localapp:80", "/x", http.StatusMovedPermanently, "https://app1.localapp/x"},
		{"a non-default port appears in the Location", 18443, "app1.localapp:18080", "/x", http.StatusMovedPermanently, "https://app1.localapp:18443/x"},
		{"the path and query are kept", 18443, "api.app1.localapp", "/a/b?c=d&e=f", http.StatusMovedPermanently, "https://api.app1.localapp:18443/a/b?c=d&e=f"},
		{"the subdomain is kept", 443, "api.app1.localapp", "/api/users", http.StatusMovedPermanently, "https://api.app1.localapp/api/users"},
		{"IPv6 literal", 443, "[::1]:80", "/", http.StatusMovedPermanently, "https://[::1]/"},
		{"IPv6 literal with a non-default port", 18443, "[::1]:80", "/", http.StatusMovedPermanently, "https://[::1]:18443/"},
		{"no Host yields 400", 443, "", "/", http.StatusBadRequest, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.target, nil)
			req.Host = tt.host
			rec := httptest.NewRecorder()
			redirectHandler(tt.httpsPort).ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tt.wantStatus)
			}
			if got := rec.Header().Get("Location"); got != tt.wantLoc {
				t.Errorf("Location = %q, want %q", got, tt.wantLoc)
			}
		})
	}
}

// listenV6Local opens a listener on an ephemeral ::1 port and returns it with
// its port. The test is skipped when IPv6 loopback is unavailable.
func listenV6Local(t *testing.T) (net.Listener, int) {
	t.Helper()
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable: %v", err)
	}
	return ln, ln.Addr().(*net.TCPAddr).Port
}

// listenV6 returns both listeners or neither: when the HTTP bind fails, the
// HTTPS listener it already opened is closed again.
func TestListenV6BothOrNeither(t *testing.T) {
	free, httpsPort := listenV6Local(t)
	free.Close()
	busy, httpPort := listenV6Local(t)
	defer busy.Close()

	httpsLn, httpLn, err := listenV6(httpsPort, httpPort)
	if err == nil {
		httpsLn.Close()
		httpLn.Close()
		t.Fatal("listenV6 succeeded although the HTTP port is occupied")
	}
	if httpsLn != nil || httpLn != nil {
		t.Errorf("listeners = %v, %v, want nil on failure", httpsLn, httpLn)
	}
	again, err := net.Listen("tcp6", net.JoinHostPort(loopbackV6, strconv.Itoa(httpsPort)))
	if err != nil {
		t.Fatalf("the HTTPS port was left open after the failure: %v", err)
	}
	again.Close()
}

// retryV6 calls serve only once the pair can be bound, which is what gates the
// AAAA answer (DESIGN.md "Architecture").
func TestRetryV6ServesOnlyAfterBind(t *testing.T) {
	busy, httpsPort := listenV6Local(t)
	free, httpPort := listenV6Local(t)
	free.Close()

	served := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go retryV6(ctx, httpsPort, httpPort, 20*time.Millisecond, func(httpsLn, httpLn net.Listener) {
		httpsLn.Close()
		httpLn.Close()
		close(served)
	})

	select {
	case <-served:
		t.Fatal("serve was called while the HTTPS port was occupied")
	case <-time.After(100 * time.Millisecond):
	}
	busy.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("serve was not called after the port became free")
	}
}
