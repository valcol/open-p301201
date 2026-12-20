package web

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestAuthManagerLifecycleAndRateLimit(t *testing.T) {
	savedHash := ""
	setupCalled := false
	am := NewAuthManager("", func(h string) error {
		savedHash = h
		return nil
	}, func() {
		setupCalled = true
	})

	if am.Configured() {
		t.Fatal("expected unconfigured initially")
	}
	if _, err := am.SetupInitialPassword("short"); err == nil {
		t.Fatal("expected short password (<8) to be rejected")
	}
	tok, err := am.SetupInitialPassword("SuperSecret123!")
	if err != nil || tok == "" || !setupCalled || !strings.HasPrefix(savedHash, "pbkdf2$60000$") {
		t.Fatalf("setup failed: err=%v tok=%q setupCalled=%v hash=%q", err, tok, setupCalled, savedHash)
	}
	if !am.Configured() {
		t.Fatal("expected configured after setup")
	}
	// Second setup attempt must fail
	if _, err := am.SetupInitialPassword("AnotherPass123!"); err == nil {
		t.Fatal("expected second setup call to be rejected")
	}

	// Session cookie authenticates
	if !am.AuthenticateRequest("192.0.2.10", "p301_session="+tok, "") {
		t.Fatal("expected valid session cookie to authenticate")
	}
	// Basic auth authenticates
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:SuperSecret123!"))
	if !am.AuthenticateRequest("192.0.2.10", "", basic) {
		t.Fatal("expected valid Basic Auth to authenticate")
	}
	// Wrong Basic auth fails
	badBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:WrongPassword"))
	if am.AuthenticateRequest("192.0.2.10", "", badBasic) {
		t.Fatal("expected wrong Basic Auth to fail")
	}

	// Logout invalidates token
	am.Logout(tok)
	if am.AuthenticateRequest("192.0.2.10", "p301_session="+tok, "") {
		t.Fatal("expected logged-out token to be rejected")
	}

	// Rate limit: 5 failed login attempts trigger lockout
	for i := 0; i < 4; i++ {
		if _, locked, ok := am.Login("192.0.2.99", "wrong-pass"); ok || locked {
			t.Fatalf("attempt %d: expected ok=false locked=false, got ok=%v locked=%v", i+1, ok, locked)
		}
	}
	if _, locked, ok := am.Login("192.0.2.99", "wrong-pass"); ok || !locked {
		t.Fatalf("5th failure should lock IP: ok=%v locked=%v", ok, locked)
	}
	// Even correct password is rejected while locked
	if _, locked, ok := am.Login("192.0.2.99", "SuperSecret123!"); ok || !locked {
		t.Fatalf("expected locked IP to stay rejected, got ok=%v locked=%v", ok, locked)
	}

	// Another IP can still log in and change password (revoking old sessions)
	tok2, locked, ok := am.Login("192.0.2.11", "SuperSecret123!")
	if !ok || locked || tok2 == "" {
		t.Fatalf("expected clean IP login to succeed: ok=%v locked=%v", ok, locked)
	}
	tok3, err := am.ChangePassword("SuperSecret123!", "NewStrongPass456!")
	if err != nil || tok3 == "" {
		t.Fatalf("ChangePassword failed: %v", err)
	}
	if am.AuthenticateRequest("192.0.2.11", "p301_session="+tok2, "") {
		t.Fatal("expected old session to be revoked after password change")
	}
	if !am.AuthenticateRequest("192.0.2.11", "p301_session="+tok3, "") {
		t.Fatal("expected new session to authenticate")
	}
}

func TestHTTPAuthEnforcement(t *testing.T) {
	am := NewAuthManager("", nil, nil)
	h := Handlers{
		Auth: am,
		GetStatus: func() StatusSnapshot {
			return StatusSnapshot{FWVersion: "v1.0.0"}
		},
		Throw: func(n int) (bool, string) {
			return true, "ok"
		},
	}

	// Before setup: /api/status and /api/throw return 403 Setup required
	if got := doRawHTTP(t, "GET /api/status HTTP/1.1\r\nHost: 192.0.2.10:8080\r\n\r\n", h); !strings.Contains(got, "403") {
		t.Fatalf("expected 403 before setup on /api/status, got %q", got)
	}
	if got := doRawHTTP(t, "GET /mjpeg HTTP/1.1\r\nHost: 192.0.2.10:8080\r\n\r\n", h); !strings.Contains(got, "403") {
		t.Fatalf("expected 403 before setup on /mjpeg, got %q", got)
	}
	// /api/auth/state is public -> 200
	if got := doRawHTTP(t, "GET /api/auth/state HTTP/1.1\r\nHost: 192.0.2.10:8080\r\n\r\n", h); !strings.Contains(got, "200") {
		t.Fatalf("expected 200 on /api/auth/state, got %q", got)
	}

	// Perform setup
	tok, err := am.SetupInitialPassword("MyCameraPass99!")
	if err != nil {
		t.Fatalf("setup: %v", err)
	}

	// Without cookie -> 401
	if got := doRawHTTP(t, "GET /api/status HTTP/1.1\r\nHost: 192.0.2.10:8080\r\n\r\n", h); !strings.Contains(got, "401") {
		t.Fatalf("expected 401 unauthenticated /api/status, got %q", got)
	}
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nX-Requested-With: p301d\r\nContent-Length: 2\r\n\r\n{}", h); !strings.Contains(got, "401") {
		t.Fatalf("expected 401 unauthenticated POST /api/throw, got %q", got)
	}

	// With valid session cookie -> 200
	if got := doRawHTTP(t, "GET /api/status HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nCookie: p301_session="+tok+"\r\n\r\n", h); !strings.Contains(got, "200") {
		t.Fatalf("expected 200 authenticated /api/status, got %q", got)
	}
	if got := doRawHTTP(t, "POST /api/throw HTTP/1.1\r\nHost: 192.0.2.10:8080\r\nCookie: p301_session="+tok+"\r\nX-Requested-With: p301d\r\nContent-Length: 11\r\n\r\n{\"count\":1}", h); !strings.Contains(got, "200") {
		t.Fatalf("expected 200 authenticated POST /api/throw, got %q", got)
	}
}
