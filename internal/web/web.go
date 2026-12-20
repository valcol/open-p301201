package web

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var mjpegClients int32

//go:embed index.html
var indexHTML []byte

type StatusSnapshot struct {
	MCUVersion        string   `json:"mcu_version"`
	MCUConnected      bool     `json:"mcu_connected"`
	FoodCoverOpen     bool     `json:"food_cover_open"`
	LensCoverClosed   bool     `json:"lens_cover_closed"`
	PTZAngle          float64  `json:"ptz_angle"`
	PTZMoving         bool     `json:"ptz_moving"`
	LightADC          int      `json:"light_adc"`
	NightMode         string   `json:"night_mode"`
	IsNight           bool     `json:"is_night"`
	StatusLED         bool     `json:"status_led"`
	TodayThrows       int      `json:"today_throws"`
	LastThrowResult   string   `json:"last_throw_result"`
	MQTTConnected     bool     `json:"mqtt_connected"`
	ESPHomeClients    int      `json:"esphome_clients"`
	ThrowSoundEnabled bool     `json:"throw_sound_enabled"`
	CallSound         string   `json:"call_sound"`
	AvailableSounds   []string `json:"available_sounds"`
	CustomSounds      []string `json:"custom_sounds"`
	ConfFreeKB        int      `json:"conf_free_kb"`
	MTDFreeKB         int      `json:"mtd_free_kb"`
	WifiSSID          string   `json:"wifi_ssid"`
	SSHRunning        bool     `json:"ssh_running"`
	TelnetRunning     bool     `json:"telnet_running"`
	FWVersion           string   `json:"fw_version"`
	GitHubRepo          string   `json:"github_repo"`
	RTSPMain            string   `json:"rtsp_main"`
	RTSPSub             string   `json:"rtsp_sub"`
	RTSPAuthEnabled     bool     `json:"rtsp_auth_enabled"`
	RTSPUser            string   `json:"rtsp_user"`
	RTSPPass            string   `json:"rtsp_pass"`
	ESPHomeNoiseEnabled bool     `json:"esphome_noise_enabled"`
	ESPHomeNoisePSK     string   `json:"esphome_noise_psk"`
	BarkDetected        bool     `json:"bark_detected"`
	TodayBarks          int      `json:"today_barks"`
	BarkEnabled         bool     `json:"bark_enabled"`
	BarkSensitivity     string   `json:"bark_sensitivity"`
	RandomPanEnabled   bool     `json:"random_pan_enabled"`
	RandomPanMaxOffset int      `json:"random_pan_max_offset"`
	RandomPanReturn    bool     `json:"random_pan_return"`
	ThrowDelayMinSec   int      `json:"throw_delay_min_sec"`
	ThrowDelayMaxSec   int      `json:"throw_delay_max_sec"`
	ThrowActive        bool     `json:"throw_active"`
}

type ConfigPayload struct {
	MQTTHost       string `json:"mqtt_host"`
	MQTTPort       int    `json:"mqtt_port"`
	MQTTUser       string `json:"mqtt_user"`
	MQTTPass       string `json:"mqtt_pass"`
	MQTTPrefix     string `json:"mqtt_prefix"`
	HADiscovery    bool   `json:"ha_discovery"`
	NightMode      string `json:"night_mode"`
	NightThreshold int    `json:"night_threshold"`
	DayThreshold   int    `json:"day_threshold"`
	StatusLED      bool   `json:"status_led"`
}

type Handlers struct {
	Auth        *AuthManager
	GetStatus   func() StatusSnapshot
	GetConfig   func() ConfigPayload
	SaveConfig  func(ConfigPayload) error
	SaveWiFi    func(ssid, psk string, reconnect bool) error
	SaveSSH     func(password, authKey string, disableTelnet bool) error
	SaveRTSP          func(enabled bool, user, pass string) error
	SaveESPHome       func(enabled bool, regenerate bool) (string, error)
	SaveBark          func(enabled bool, sensitivity string)
	SaveThrowSettings func(randomPan bool, maxOffset int, returnInit bool, delayMin, delayMax int)
	ApplyOTA          func(zipBytes []byte) error
	Throw             func(count int) (bool, string)
	CancelThrow       func()
	PTZAction   func(action string, angle float64) error
	SetNight    func(mode string)
	SetLED      func(on bool)
	SetSound    func(enabled bool, callSound string)
	UploadSound func(name string, wav []byte) (string, error)
	RecordSound func(name string, seconds int) (string, error)
	DeleteSound func(name string) error
	CallPet     func() error
	Rollback    func() error
}

func writeResp(conn net.Conn, status, contentType string, body []byte) {
	writeRespExtra(conn, status, contentType, "", body)
}

func writeRespExtra(conn net.Conn, status, contentType, extraHeaders string, body []byte) {
	hdr := fmt.Sprintf("HTTP/1.1 %s\r\nContent-Type: %s\r\nContent-Length: %d\r\nCache-Control: no-store\r\n%sConnection: close\r\n\r\n", status, contentType, len(body), extraHeaders)
	_, _ = conn.Write([]byte(hdr))
	_, _ = conn.Write(body)
}

func readBoundedLine(br *bufio.Reader, maxLen int) (string, error) {
	line, err := br.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	if len(line) > maxLen {
		return "", fmt.Errorf("line too long")
	}
	return strings.TrimRight(string(line), "\r\n"), nil
}

// isAllowedHost blocks DNS rebinding: a hostile site rebinding its own domain to the
// camera's IP sends its domain in Host (and Origin), so only IP literals and local
// names are accepted. An empty Host (HTTP/1.0 tools) is allowed.
func isAllowedHost(hostHdr string) bool {
	if hostHdr == "" {
		return true
	}
	host := hostHdr
	if h, _, err := net.SplitHostPort(hostHdr); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.Trim(host, "[]"), ".")
	if net.ParseIP(host) != nil {
		return true
	}
	host = strings.ToLower(host)
	return host == "localhost" || host == "open-p301201" || host == "open-p301201.local"
}

func checkMutationCSRF(method, hostHdr, originHdr, xrwHdr string) (string, bool) {
	if method != "POST" {
		return "405 Method Not Allowed", false
	}
	// Require non-simple header to block cross-site form/fetch CSRF from arbitrary websites
	if !strings.EqualFold(strings.TrimSpace(xrwHdr), "p301d") {
		return "403 Forbidden", false
	}
	if originHdr != "" && hostHdr != "" {
		if u, err := url.Parse(originHdr); err != nil || !strings.EqualFold(u.Host, hostHdr) {
			return "403 Forbidden", false
		}
	}
	return "", true
}

func handleConn(conn net.Conn, h Handlers) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("web handler panic recovered: %v", r)
		}
		_ = conn.Close()
	}()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReaderSize(conn, 4096)
	reqLine, err := readBoundedLine(br, 2048)
	if err != nil {
		return
	}
	parts := strings.Fields(reqLine)
	if len(parts) < 2 {
		return
	}
	method, rawPath := parts[0], parts[1]
	pathParts := strings.SplitN(rawPath, "?", 2)
	path := pathParts[0]
	queryStr := ""
	if len(pathParts) == 2 {
		queryStr = pathParts[1]
	}

	contentLen := 0
	var hostHdr, originHdr, xrwHdr, cookieHdr, authHdr string
	for hdrCount := 0; hdrCount < 64; hdrCount++ {
		line, err := readBoundedLine(br, 2048)
		if err != nil {
			return
		}
		if line == "" {
			break
		}
		if kv := strings.SplitN(line, ":", 2); len(kv) == 2 {
			k := strings.TrimSpace(kv[0])
			v := strings.TrimSpace(kv[1])
			switch {
			case strings.EqualFold(k, "Content-Length"):
				cl, cerr := strconv.Atoi(v)
				if cerr != nil || cl < 0 {
					writeResp(conn, "400 Bad Request", "text/plain", []byte("invalid Content-Length"))
					return
				}
				contentLen = cl
			case strings.EqualFold(k, "Host"):
				hostHdr = v
			case strings.EqualFold(k, "Origin"):
				originHdr = v
			case strings.EqualFold(k, "X-Requested-With"):
				xrwHdr = v
			case strings.EqualFold(k, "Cookie"):
				cookieHdr = v
			case strings.EqualFold(k, "Authorization"):
				authHdr = v
			}
		}
	}
	clientIP := "unknown"
	if ra := conn.RemoteAddr(); ra != nil {
		if ip, _, err := net.SplitHostPort(ra.String()); err == nil {
			clientIP = ip
		} else {
			clientIP = ra.String()
		}
	}
	if !isAllowedHost(hostHdr) {
		writeResp(conn, "421 Misdirected Request", "text/plain", []byte("invalid Host header (use the camera's IP address)"))
		return
	}
	maxBody := 262144
	if path == "/api/ota" {
		maxBody = 2621440 // 2.5 MiB max for p301d.zip OTA upload
		_ = conn.SetDeadline(time.Now().Add(45 * time.Second))
	} else if path == "/api/throw" {
		_ = conn.SetDeadline(time.Now().Add(60 * time.Second))
	}
	if contentLen > maxBody {
		writeResp(conn, "413 Payload Too Large", "text/plain", []byte("payload too large"))
		return
	}
	var body []byte
	if contentLen > 0 {
		body = make([]byte, contentLen)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
	}

	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeResp(conn, "200 OK", "application/json", b)
	}
	requirePost := func() bool {
		if st, ok := checkMutationCSRF(method, hostHdr, originHdr, xrwHdr); !ok {
			writeResp(conn, st, "text/plain", []byte(st))
			return false
		}
		return true
	}

	// Auth endpoints & global authentication gate (when AuthManager is attached)
	if h.Auth != nil {
		switch path {
		case "/api/auth/state":
			writeJSON(map[string]any{
				"configured":    h.Auth.Configured(),
				"authenticated": h.Auth.AuthenticateRequest(clientIP, cookieHdr, authHdr),
			})
			return
		case "/api/auth/setup":
			if !requirePost() {
				return
			}
			var req struct {
				Password string `json:"password"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeResp(conn, "400 Bad Request", "application/json", []byte(`{"ok":false,"error":"invalid JSON"}`))
				return
			}
			tok, err := h.Auth.SetupInitialPassword(req.Password)
			if err != nil {
				b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
				writeResp(conn, "400 Bad Request", "application/json", b)
				return
			}
			cookie := fmt.Sprintf("Set-Cookie: %s=%s; Path=/; HttpOnly; SameSite=Strict\r\n", sessionCookie, tok)
			writeRespExtra(conn, "200 OK", "application/json", cookie, []byte(`{"ok":true}`))
			return
		case "/api/auth/login":
			if !requirePost() {
				return
			}
			if !h.Auth.Configured() {
				writeResp(conn, "403 Forbidden", "application/json", []byte(`{"ok":false,"error":"setup required"}`))
				return
			}
			var req struct {
				Password string `json:"password"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeResp(conn, "400 Bad Request", "application/json", []byte(`{"ok":false,"error":"invalid JSON"}`))
				return
			}
			tok, locked, ok := h.Auth.Login(clientIP, req.Password)
			if locked {
				writeResp(conn, "429 Too Many Requests", "application/json", []byte(`{"ok":false,"error":"too many failed attempts, try again in 60s"}`))
				return
			}
			if !ok {
				writeResp(conn, "401 Unauthorized", "application/json", []byte(`{"ok":false,"error":"invalid password"}`))
				return
			}
			cookie := fmt.Sprintf("Set-Cookie: %s=%s; Path=/; HttpOnly; SameSite=Strict\r\n", sessionCookie, tok)
			writeRespExtra(conn, "200 OK", "application/json", cookie, []byte(`{"ok":true}`))
			return
		case "/api/auth/logout":
			if !requirePost() {
				return
			}
			h.Auth.Logout(extractCookie(cookieHdr, sessionCookie))
			cookie := fmt.Sprintf("Set-Cookie: %s=; Path=/; Max-Age=0; HttpOnly; SameSite=Strict\r\n", sessionCookie)
			writeRespExtra(conn, "200 OK", "application/json", cookie, []byte(`{"ok":true}`))
			return
		}

		// Protect every route except GET / (which renders the lock/setup screen in JS)
		if path != "/" {
			if !h.Auth.Configured() {
				writeResp(conn, "403 Forbidden", "application/json", []byte(`{"ok":false,"error":"setup required"}`))
				return
			}
			if !h.Auth.AuthenticateRequest(clientIP, cookieHdr, authHdr) {
				extra := ""
				if path == "/mjpeg" || path == "/snapshot.jpg" {
					extra = "WWW-Authenticate: Basic realm=\"Open-P301201\"\r\n"
				}
				writeRespExtra(conn, "401 Unauthorized", "application/json", extra, []byte(`{"ok":false,"error":"authentication required"}`))
				return
			}
		}

		if path == "/api/auth/password" {
			if !requirePost() {
				return
			}
			var req struct {
				CurrentPassword string `json:"current_password"`
				NewPassword     string `json:"new_password"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeResp(conn, "400 Bad Request", "application/json", []byte(`{"ok":false,"error":"invalid JSON"}`))
				return
			}
			tok, err := h.Auth.ChangePassword(req.CurrentPassword, req.NewPassword)
			if err != nil {
				b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
				writeResp(conn, "400 Bad Request", "application/json", b)
				return
			}
			cookie := fmt.Sprintf("Set-Cookie: %s=%s; Path=/; HttpOnly; SameSite=Strict\r\n", sessionCookie, tok)
			writeRespExtra(conn, "200 OK", "application/json", cookie, []byte(`{"ok":true}`))
			return
		}
	}

	switch path {
	case "/":
		writeResp(conn, "200 OK", "text/html; charset=utf-8", indexHTML)
	case "/mjpeg":
		serveMJPEG(conn)
		return
	case "/snapshot.jpg":
		b, err := os.ReadFile("/tmp/snapshot.jpg")
		if err != nil {
			writeResp(conn, "503 Service Unavailable", "text/plain", []byte("snapshot unavailable"))
			return
		}
		writeResp(conn, "200 OK", "image/jpeg", b)
	case "/api/status":
		writeJSON(h.GetStatus())
	case "/api/config":
		if method == "GET" {
			cfg := h.GetConfig()
			cfg.MQTTPass = ""
			writeJSON(cfg)
			return
		}
		if !requirePost() {
			return
		}
		var cfg ConfigPayload
		if err := json.Unmarshal(body, &cfg); err != nil {
			writeResp(conn, "400 Bad Request", "text/plain", []byte(err.Error()))
			return
		}
		if err := h.SaveConfig(cfg); err != nil {
			writeResp(conn, "500 Internal Server Error", "text/plain", []byte(err.Error()))
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/throw":
		if !requirePost() {
			return
		}
		var req struct {
			Count int `json:"count"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Count < 1 {
			req.Count = 1
		}
		ok, msg := h.Throw(req.Count)
		writeJSON(map[string]any{"ok": ok, "result": msg, "async": msg == "started"})
	case "/api/throw/cancel":
		if !requirePost() {
			return
		}
		if h.CancelThrow != nil {
			h.CancelThrow()
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/ptz":
		if !requirePost() {
			return
		}
		var req struct {
			Action string  `json:"action"`
			Angle  float64 `json:"angle"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeResp(conn, "400 Bad Request", "text/plain", []byte(err.Error()))
			return
		}
		if err := h.PTZAction(req.Action, req.Angle); err != nil {
			writeResp(conn, "500 Internal Server Error", "text/plain", []byte(err.Error()))
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/night":
		if !requirePost() {
			return
		}
		var req struct {
			Mode string `json:"mode"`
		}
		_ = json.Unmarshal(body, &req)
		h.SetNight(req.Mode)
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/led":
		if !requirePost() {
			return
		}
		var req struct {
			On bool `json:"on"`
		}
		_ = json.Unmarshal(body, &req)
		h.SetLED(req.On)
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/sound":
		if !requirePost() {
			return
		}
		var req struct {
			Enabled   bool   `json:"throw_sound_enabled"`
			CallSound string `json:"call_sound"`
		}
		_ = json.Unmarshal(body, &req)
		if h.SetSound != nil {
			h.SetSound(req.Enabled, req.CallSound)
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/sound/upload":
		if !requirePost() || h.UploadSound == nil {
			return
		}
		q, _ := url.ParseQuery(queryStr)
		name := q.Get("name")
		if len(body) == 0 {
			writeJSON(map[string]any{"ok": false, "error": "empty or oversized file (max 256 KB)"})
			return
		}
		saved, err := h.UploadSound(name, body)
		if err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(map[string]any{"ok": true, "name": saved})
	case "/api/sound/record":
		if !requirePost() || h.RecordSound == nil {
			return
		}
		var req struct {
			Name    string `json:"name"`
			Seconds int    `json:"seconds"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Seconds < 1 {
			req.Seconds = 4
		}
		if req.Name == "" {
			req.Name = "cam_voice"
		}
		saved, err := h.RecordSound(req.Name, req.Seconds)
		if err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(map[string]any{"ok": true, "name": saved})
	case "/api/sound/delete":
		if !requirePost() || h.DeleteSound == nil {
			return
		}
		var req struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(body, &req)
		if err := h.DeleteSound(req.Name); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/call":
		if !requirePost() {
			return
		}
		err := h.CallPet()
		if err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/wifi":
		if !requirePost() || h.SaveWiFi == nil {
			return
		}
		var req struct {
			SSID      string `json:"ssid"`
			PSK       string `json:"psk"`
			Reconnect bool   `json:"reconnect"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := h.SaveWiFi(req.SSID, req.PSK, req.Reconnect); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/ssh":
		if !requirePost() || h.SaveSSH == nil {
			return
		}
		var req struct {
			Password      string `json:"password"`
			AuthKey       string `json:"authorized_key"`
			DisableTelnet bool   `json:"disable_telnet"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := h.SaveSSH(req.Password, req.AuthKey, req.DisableTelnet); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/rtsp":
		if !requirePost() || h.SaveRTSP == nil {
			return
		}
		var req struct {
			Enabled  bool   `json:"enabled"`
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		if err := h.SaveRTSP(req.Enabled, req.Username, req.Password); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/esphome":
		if !requirePost() || h.SaveESPHome == nil {
			return
		}
		var req struct {
			Enabled    bool `json:"enabled"`
			Regenerate bool `json:"regenerate"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		psk, err := h.SaveESPHome(req.Enabled, req.Regenerate)
		if err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeJSON(map[string]any{"ok": true, "psk": psk})
	case "/api/bark":
		if !requirePost() || h.SaveBark == nil {
			return
		}
		var req struct {
			Enabled     bool   `json:"enabled"`
			Sensitivity string `json:"sensitivity"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		h.SaveBark(req.Enabled, req.Sensitivity)
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/throw_settings":
		if !requirePost() || h.SaveThrowSettings == nil {
			return
		}
		var req struct {
			RandomPanEnabled   bool `json:"random_pan_enabled"`
			RandomPanMaxOffset int  `json:"random_pan_max_offset"`
			RandomPanReturn    bool `json:"random_pan_return"`
			ThrowDelayMinSec   int  `json:"throw_delay_min_sec"`
			ThrowDelayMaxSec   int  `json:"throw_delay_max_sec"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		h.SaveThrowSettings(req.RandomPanEnabled, req.RandomPanMaxOffset, req.RandomPanReturn, req.ThrowDelayMinSec, req.ThrowDelayMaxSec)
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/ota":
		if !requirePost() || h.ApplyOTA == nil {
			return
		}
		if len(body) == 0 {
			writeJSON(map[string]any{"ok": false, "error": "empty or oversized archive (max 2.5 MB)"})
			return
		}
		if err := h.ApplyOTA(body); err != nil {
			writeJSON(map[string]any{"ok": false, "error": err.Error()})
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	case "/api/rollback":
		if !requirePost() {
			return
		}
		if err := h.Rollback(); err != nil {
			writeResp(conn, "500 Internal Server Error", "text/plain", []byte(err.Error()))
			return
		}
		writeResp(conn, "200 OK", "application/json", []byte(`{"ok":true}`))
	default:
		writeResp(conn, "404 Not Found", "text/plain", []byte("not found"))
	}
}

func serveMJPEG(conn net.Conn) {
	if atomic.AddInt32(&mjpegClients, 1) > 4 {
		atomic.AddInt32(&mjpegClients, -1)
		writeResp(conn, "503 Service Unavailable", "text/plain", []byte("too many mjpeg clients"))
		return
	}
	defer atomic.AddInt32(&mjpegClients, -1)

	_ = conn.SetDeadline(time.Time{})
	hdr := "HTTP/1.1 200 OK\r\n" +
		"Content-Type: multipart/x-mixed-replace; boundary=frame\r\n" +
		"Cache-Control: no-store, no-cache, must-revalidate\r\n" +
		"Pragma: no-cache\r\n" +
		"Connection: close\r\n\r\n"
	if _, err := conn.Write([]byte(hdr)); err != nil {
		return
	}
	var lastMod time.Time
	lastSent := time.Now()
	for {
		st, err := os.Stat("/tmp/snapshot.jpg")
		if err == nil && !st.ModTime().Equal(lastMod) && st.Size() > 512 {
			b, rerr := os.ReadFile("/tmp/snapshot.jpg")
			if rerr == nil && len(b) > 512 && b[0] == 0xff && b[1] == 0xd8 && b[len(b)-2] == 0xff && b[len(b)-1] == 0xd9 {
				lastMod = st.ModTime()
				lastSent = time.Now()
				_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
				part := fmt.Sprintf("--frame\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(b))
				if _, werr := conn.Write([]byte(part)); werr != nil {
					return
				}
				if _, werr := conn.Write(b); werr != nil {
					return
				}
				if _, werr := conn.Write([]byte("\r\n")); werr != nil {
					return
				}
			}
		} else if time.Since(lastSent) > 30*time.Second {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
}

func Start(addr string, h Handlers) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			continue
		}
		go handleConn(conn, h)
	}
}
