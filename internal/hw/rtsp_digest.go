package hw

import (
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

var (
	rtspCredMu sync.RWMutex
	rtspUser   string
	rtspPass   string
)

// SetRTSPCredentials updates the credentials used by local RTSP clients (mic recording and backchannel playback).
func SetRTSPCredentials(user, pass string) {
	rtspCredMu.Lock()
	rtspUser = strings.TrimSpace(user)
	rtspPass = pass
	rtspCredMu.Unlock()
}

func getRTSPCredentials() (string, string) {
	rtspCredMu.RLock()
	defer rtspCredMu.RUnlock()
	return rtspUser, rtspPass
}

// BuildRTSPAuthHeader computes an Authorization header value for a 401 WWW-Authenticate challenge (Digest MD5 or Basic).
func BuildRTSPAuthHeader(wwwAuth, method, uri, user, pass string) (string, bool) {
	if user == "" && pass == "" {
		return "", false
	}
	lower := strings.ToLower(strings.TrimSpace(wwwAuth))
	if strings.HasPrefix(lower, "digest ") {
		realm := parseDigestParam(wwwAuth, "realm")
		nonce := parseDigestParam(wwwAuth, "nonce")
		if realm == "" || nonce == "" {
			return "", false
		}
		ha1 := md5Hex(user + ":" + realm + ":" + pass)
		ha2 := md5Hex(method + ":" + uri)
		resp := md5Hex(ha1 + ":" + nonce + ":" + ha2)
		return fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", response="%s"`,
			escapeQuoted(user), escapeQuoted(realm), escapeQuoted(nonce), escapeQuoted(uri), resp), true
	}
	if strings.HasPrefix(lower, "basic") {
		tok := base64.StdEncoding.EncodeToString([]byte(user + ":" + pass))
		return "Basic " + tok, true
	}
	return "", false
}

// extractWWWAuthenticate returns the first WWW-Authenticate header value from a raw RTSP response header block.
func extractWWWAuthenticate(rawHeaders string) string {
	for _, line := range strings.Split(rawHeaders, "\n") {
		tl := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(tl), "www-authenticate:") {
			return strings.TrimSpace(tl[len("www-authenticate:"):])
		}
	}
	return ""
}

func parseDigestParam(header, key string) string {
	want := strings.ToLower(key) + "="
	// Skip leading "Digest "
	rest := header
	if idx := strings.IndexByte(rest, ' '); idx >= 0 {
		rest = rest[idx+1:]
	}
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " \t,")
		if rest == "" {
			break
		}
		eq := strings.IndexByte(rest, '=')
		if eq < 0 {
			break
		}
		k := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = strings.TrimLeft(rest[eq+1:], " \t")
		var val string
		if strings.HasPrefix(rest, "\"") {
			rest = rest[1:]
			var sb strings.Builder
			for len(rest) > 0 {
				if rest[0] == '\\' && len(rest) >= 2 {
					sb.WriteByte(rest[1])
					rest = rest[2:]
					continue
				}
				if rest[0] == '"' {
					rest = rest[1:]
					break
				}
				sb.WriteByte(rest[0])
				rest = rest[1:]
			}
			val = sb.String()
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				val = strings.TrimSpace(rest)
				rest = ""
			} else {
				val = strings.TrimSpace(rest[:end])
				rest = rest[end+1:]
			}
		}
		if k == want[:len(want)-1] {
			return val
		}
	}
	return ""
}

func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func escapeQuoted(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, `"`, `\"`)
}
