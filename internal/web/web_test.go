package web

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

func doRawHTTP(t *testing.T, raw string, h Handlers) string {
	t.Helper()
	c1, c2 := net.Pipe()
	go handleConn(c2, h)
	defer c1.Close()
	if _, err := c1.Write([]byte(raw)); err != nil {
		t.Fatalf("write: %v", err)
	}
	br := bufio.NewReader(c1)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read status: %v", err)
	}
	return strings.TrimSpace(line)
}

func TestCSRFAndLimits(t *testing.T) {
	called := false
	h := Handlers{
		Throw: func(n int) (bool, string) {
			called = true
			return true, "ok"
		},
		GetStatus: func() StatusSnapshot { return StatusSnapshot{} },
	}

	// 1. GET on mutating endpoint -> 405
	if got := doRawHTTP(t, "GET /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\n\r\n", h); !strings.Contains(got, "405") {
		t.Fatalf("expected 405 on GET /api/throw, got %q", got)
	}

	// 2. POST without X-Requested-With -> 403
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nContent-Length: 2\r\n\r\n{}", h); !strings.Contains(got, "403") {
		t.Fatalf("expected 403 without X-Requested-With, got %q", got)
	}

	// 3. POST with mismatched Origin -> 403
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nOrigin: https://evil.example\r\nX-Requested-With: p301d\r\nContent-Length: 2\r\n\r\n{}", h); !strings.Contains(got, "403") {
		t.Fatalf("expected 403 on cross-origin, got %q", got)
	}

	// 4. Oversized Content-Length -> 413
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nX-Requested-With: p301d\r\nContent-Length: 9999999\r\n\r\n", h); !strings.Contains(got, "413") {
		t.Fatalf("expected 413 on oversized body, got %q", got)
	}
	if called {
		t.Fatalf("handler should not have been called for rejected requests")
	}

	// 5. Valid same-origin POST with X-Requested-With -> 200
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nOrigin: http://192.0.2.10:8080\r\nX-Requested-With: p301d\r\nContent-Length: 11\r\n\r\n{\"count\":1}", h); !strings.Contains(got, "200 OK") {
		t.Fatalf("expected 200 OK on valid request, got %q", got)
	}
	if !called {
		t.Fatalf("expected handler to be called on valid request")
	}
}

func TestDNSRebindingBlocked(t *testing.T) {
	called := false
	h := Handlers{
		Throw:     func(n int) (bool, string) { called = true; return true, "ok" },
		GetStatus: func() StatusSnapshot { return StatusSnapshot{} },
	}
	// Rebound hostile domain: Origin and Host match each other, custom header is same-origin
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: evil.example:8080\r\nOrigin: http://evil.example:8080\r\nX-Requested-With: p301d\r\nContent-Length: 2\r\n\r\n{}", h); !strings.Contains(got, "421") {
		t.Fatalf("expected 421 on rebound Host, got %q", got)
	}
	if got := doRawHTTP(t, "GET /api/status HTTP/1.1\r\nHost: evil.example:8080\r\n\r\n", h); !strings.Contains(got, "421") {
		t.Fatalf("expected 421 on rebound GET, got %q", got)
	}
	if called {
		t.Fatalf("handler must not run for rebound Host")
	}
	for _, host := range []string{"192.0.2.10:8080", "192.0.2.10", "[fe80::1]:8080", "open-p301201.local:8080", "OPEN-P301201.local.", "localhost:8080"} {
		if !isAllowedHost(host) {
			t.Errorf("expected Host %q to be allowed", host)
		}
	}
	for _, host := range []string{"evil.example", "192.0.2.10.nip.io:8080", "open-p301201.local.evil.example"} {
		if isAllowedHost(host) {
			t.Errorf("expected Host %q to be rejected", host)
		}
	}
}
