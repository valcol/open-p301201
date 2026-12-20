package hw

import (
	"strings"
	"testing"
)

func TestBuildRTSPAuthHeaderDigestAndBasic(t *testing.T) {
	// Live555-style Digest challenge
	ch := `Digest realm="LIVE555 Streaming Media", nonce="8c9b0123456789abcdef0123456789ab"`
	hdr, ok := BuildRTSPAuthHeader(ch, "DESCRIBE", "rtsp://127.0.0.1:554/ch0", "p301", "secret123")
	if !ok {
		t.Fatal("expected Digest header to be built")
	}
	wantHA1 := md5Hex("p301:LIVE555 Streaming Media:secret123")
	wantHA2 := md5Hex("DESCRIBE:rtsp://127.0.0.1:554/ch0")
	wantResp := md5Hex(wantHA1 + ":8c9b0123456789abcdef0123456789ab:" + wantHA2)
	if !strings.Contains(hdr, `username="p301"`) || !strings.Contains(hdr, `response="`+wantResp+`"`) {
		t.Fatalf("unexpected Digest header: %s", hdr)
	}

	// Basic fallback
	bh, ok := BuildRTSPAuthHeader(`Basic realm="camera"`, "DESCRIBE", "rtsp://127.0.0.1:554/ch0", "p301", "secret123")
	if !ok || !strings.HasPrefix(bh, "Basic ") {
		t.Fatalf("unexpected Basic header: %q ok=%v", bh, ok)
	}

	// Empty credentials -> false
	if _, ok := BuildRTSPAuthHeader(ch, "DESCRIBE", "rtsp://127.0.0.1:554/ch0", "", ""); ok {
		t.Fatal("expected empty credentials to return ok=false")
	}
}
