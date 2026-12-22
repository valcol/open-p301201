//go:build linux

package main

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"open-p301201/internal/csprng"
	"open-p301201/internal/esphome"
	"open-p301201/internal/hw"
	"open-p301201/internal/mcu"
	"open-p301201/internal/mdns"
	"open-p301201/internal/mqtt"
	"open-p301201/internal/web"
)

const (
	defaultCallSound = "treat_chime.wav" // built-in, always available (factory WAVs may be missing)
	cfgPath          = "/mnt/conf/p301d.json"
	statePath        = "/mnt/conf/p301d_state.json"
)

// Build-time metadata injected via -ldflags in GitHub Actions
var (
	fwVersion  = "v1.0.0-dev"
	githubRepo = ""
)

type Config struct {
	MQTTHost          string `json:"mqtt_host"`
	MQTTPort          int    `json:"mqtt_port"`
	MQTTUser          string `json:"mqtt_user"`
	MQTTPass          string `json:"mqtt_pass"`
	MQTTPrefix        string `json:"mqtt_prefix"`
	HADiscovery       bool   `json:"ha_discovery"`
	NightMode         string `json:"night_mode"` // "auto", "day", "night"
	NightThreshold    int    `json:"night_threshold"`
	DayThreshold      int    `json:"day_threshold"`
	StatusLED           bool   `json:"status_led"`
	ThrowSoundEnabled   bool   `json:"throw_sound_enabled"`
	CallSound           string `json:"call_sound"`
	WebAuthHash         string `json:"web_auth_hash,omitempty"`
	RTSPAuthEnabled     bool   `json:"rtsp_auth_enabled"`
	RTSPUser            string `json:"rtsp_user,omitempty"`
	RTSPPass            string `json:"rtsp_pass,omitempty"`
	ESPHomeNoiseEnabled bool   `json:"esphome_noise_enabled"`
	ESPHomeNoisePSK     string `json:"esphome_noise_psk,omitempty"`
	BarkEnabled         bool   `json:"bark_enabled"`
	BarkSensitivity     string `json:"bark_sensitivity,omitempty"`
	RandomPanEnabled    bool   `json:"random_pan_enabled"`
	RandomPanMaxOffset  int    `json:"random_pan_max_offset"`
	RandomPanReturn     bool   `json:"random_pan_return"`
	ThrowDelayMinSec    int    `json:"throw_delay_min_sec"`
	ThrowDelayMaxSec    int    `json:"throw_delay_max_sec"`
}

type DailyState struct {
	Date        string `json:"date"`
	TodayThrows int    `json:"today_throws"`
	TodayBarks  int    `json:"today_barks"`
}

type App struct {
	mu              sync.Mutex
	throwMu         sync.Mutex
	throwActive     bool
	throwCancelCh   chan struct{}
	ptzTrackMu      sync.Mutex
	ptzTrackGen     uint64
	cfg             Config
	state           DailyState
	mcu             *mcu.Client
	hw              *hw.Hardware
	mq              *mqtt.Client
	esp             *esphome.Server
	mdnsResp        *mdns.Responder
	auth            *web.AuthManager
	barkMon         *hw.BarkMonitor
	barkActiveUntil time.Time
	throwCount      int
	lastResult      string
	lastLightADC    int
	lastLensCov     bool
	localIP         string
	macAddr         string
}

func defaultConfig() Config {
	return Config{
		MQTTPort:           1883,
		MQTTPrefix:         "open_p301201",
		HADiscovery:        true,
		NightMode:          "auto",
		NightThreshold:     300,
		DayThreshold:       900,
		StatusLED:          true,
		ThrowSoundEnabled:  true,
		CallSound:          defaultCallSound,
		BarkSensitivity:    "medium",
		RandomPanMaxOffset: 45,
		RandomPanReturn:    true,
	}
}

func getLocalMAC() string {
	for _, p := range []string{"/sys/class/net/wlan0/address", "/sys/class/net/eth0/address"} {
		if b, err := os.ReadFile(p); err == nil {
			s := strings.ToUpper(strings.TrimSpace(string(b)))
			if len(s) == 17 {
				return s
			}
		}
	}
	return "02:50:33:30:31:01"
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	_ = f.Sync()
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func getLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "0.0.0.0"
	}
	for _, iface := range ifaces {
		if iface.Name == "wlan0" || iface.Name == "eth0" {
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
					return ipnet.IP.String()
				}
			}
		}
	}
	return "0.0.0.0"
}

func readWifiSSID() string {
	b, err := os.ReadFile("/mnt/conf/wpa_supplicant.conf")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ssid=") {
			v := strings.TrimPrefix(line, "ssid=")
			return strings.Trim(v, "\"'")
		}
	}
	return ""
}

func isLocalPortOpen(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func saveWiFiConfig(ssid, psk string, reconnect bool) error {
	ssid = strings.TrimSpace(ssid)
	if ssid == "" || len(ssid) > 32 || hasControlChars(ssid) {
		return errors.New("invalid SSID (1..32 printable characters)")
	}
	if psk != "" && (len(psk) < 8 || len(psk) > 63 || hasControlChars(psk)) {
		return errors.New("invalid WPA password (8..63 printable characters, or empty for open network)")
	}
	esc := func(s string) string {
		s = strings.ReplaceAll(s, "\\", "\\\\")
		return strings.ReplaceAll(s, "\"", "\\\"")
	}
	var cfg string
	if psk == "" {
		cfg = fmt.Sprintf("ctrl_interface=/var/run/wpa_supplicant\nupdate_config=1\n\nnetwork={\n\tssid=\"%s\"\n\tkey_mgmt=NONE\n}\n", esc(ssid))
	} else {
		cfg = fmt.Sprintf("ctrl_interface=/var/run/wpa_supplicant\nupdate_config=1\n\nnetwork={\n\tssid=\"%s\"\n\tpsk=\"%s\"\n}\n", esc(ssid), esc(psk))
	}
	if err := writeFileAtomic("/mnt/conf/wpa_supplicant.conf", []byte(cfg), 0600); err != nil {
		return err
	}
	_ = exec.Command("sync").Run()
	if reconnect {
		go func() {
			time.Sleep(400 * time.Millisecond)
			_ = exec.Command("/bin/sh", "-c", "killall wpa_supplicant udhcpc 2>/dev/null; sleep 1; ifconfig wlan0 down; ifconfig wlan0 up; wpa_supplicant -Dnl80211 -i wlan0 -c /mnt/conf/wpa_supplicant.conf & udhcpc -b -i wlan0 -x hostname:open-p301201 -x lease:300 -s /mnt/net_tool/udhcpc/default.script &").Start()
		}()
	}
	return nil
}

func saveSSHConfig(password, authKey string, disableTelnet bool) error {
	password = strings.TrimSpace(password)
	authKey = strings.TrimSpace(authKey)

	if password != "" {
		if len(password) < 4 || hasControlChars(password) {
			return errors.New("invalid SSH password (min 4 printable characters)")
		}
		// Pass password via stdin so it never appears in /proc/<pid>/cmdline or gets parsed as a flag
		cmd := exec.Command("cryptpw", "-m", "md5")
		cmd.Stdin = strings.NewReader(password + "\n")
		out, err := cmd.Output()
		if err != nil {
			return fmt.Errorf("cryptpw: %w", err)
		}
		hash := strings.TrimSpace(string(out))
		if !strings.HasPrefix(hash, "$") || len(hash) < 16 {
			return errors.New("invalid password hash generated by cryptpw")
		}
		// Preserve existing non-root entries in /etc/shadow
		baseShadow, err := os.ReadFile("/mnt/conf/shadow")
		if err != nil {
			baseShadow, _ = os.ReadFile("/etc/shadow")
		}
		var outLines []string
		replaced := false
		for _, line := range strings.Split(strings.TrimRight(string(baseShadow), "\n"), "\n") {
			if strings.HasPrefix(line, "root:") {
				outLines = append(outLines, fmt.Sprintf("root:%s:10933:0:99999:7:::", hash))
				replaced = true
			} else if line != "" {
				outLines = append(outLines, line)
			}
		}
		if !replaced {
			outLines = append(outLines, fmt.Sprintf("root:%s:10933:0:99999:7:::", hash))
		}
		if err := writeFileAtomic("/mnt/conf/shadow", []byte(strings.Join(outLines, "\n")+"\n"), 0600); err != nil {
			return err
		}
		_ = exec.Command("/bin/sh", "-c", "grep -q '/etc/shadow' /proc/mounts || mount --bind /mnt/conf/shadow /etc/shadow").Run()
	}

	if authKey != "" {
		if hasControlChars(authKey) {
			return errors.New("invalid SSH public key (must be a single line)")
		}
		fields := strings.Fields(authKey)
		validType := len(fields) >= 2 && (fields[0] == "ssh-ed25519" || fields[0] == "ssh-rsa" ||
			fields[0] == "ecdsa-sha2-nistp256" || fields[0] == "ecdsa-sha2-nistp384" || fields[0] == "ecdsa-sha2-nistp521")
		if !validType || len(fields[1]) < 32 {
			return errors.New("invalid SSH public key (expected ssh-ed25519 / ssh-rsa / ecdsa-sha2-nistp...)")
		}
		if err := os.MkdirAll("/mnt/conf/root/.ssh", 0700); err != nil {
			return err
		}
		if err := writeFileAtomic("/mnt/conf/root/.ssh/authorized_keys", []byte(authKey+"\n"), 0600); err != nil {
			return err
		}
		_ = exec.Command("/bin/sh", "-c", "grep -q ' /root ' /proc/mounts || mount --bind /mnt/conf/root /root").Run()
	}

	if disableTelnet {
		if !isLocalPortOpen(22) {
			return errors.New("refusing to disable Telnet: SSH (:22) is not running")
		}
		hasPass := false
		if sh, err := os.ReadFile("/mnt/conf/shadow"); err == nil {
			for _, line := range strings.Split(string(sh), "\n") {
				if strings.HasPrefix(line, "root:") {
					parts := strings.Split(line, ":")
					if len(parts) >= 2 && strings.HasPrefix(parts[1], "$") && len(parts[1]) > 10 {
						hasPass = true
					}
				}
			}
		}
		fi, keyErr := os.Stat("/mnt/conf/root/.ssh/authorized_keys")
		hasKey := keyErr == nil && !fi.IsDir() && fi.Size() > 20
		if !hasPass && !hasKey {
			return errors.New("set an SSH password or public key first before disabling Telnet")
		}
		if b, err := os.ReadFile("/mnt/conf/mount_appfs.sh"); err == nil {
			var lines []string
			for _, l := range strings.Split(string(b), "\n") {
				if strings.Contains(l, "telnetd") {
					continue
				}
				lines = append(lines, l)
			}
			if err := writeFileAtomic("/mnt/conf/mount_appfs.sh", []byte(strings.Join(lines, "\n")), 0755); err != nil {
				return fmt.Errorf("write mount_appfs.sh: %w", err)
			}
		}
		_ = exec.Command("killall", "telnetd").Run()
	}

	_ = exec.Command("sync").Run()
	return nil
}

var otaMu sync.Mutex

func applyLocalOTA(zipBytes []byte) error {
	if !otaMu.TryLock() {
		return errors.New("an OTA update is already in progress")
	}
	defer otaMu.Unlock()

	if len(zipBytes) < 100*1024 || len(zipBytes) > 2560*1024 {
		return errors.New("invalid archive size (expected 100 KB .. 2.5 MB)")
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return fmt.Errorf("invalid ZIP archive: %w", err)
	}
	// Strict anti-ZipSlip / anti-ZipBomb validation: single regular file named exactly "p301d"
	if len(zr.File) != 1 {
		return errors.New("ZIP must contain only the 'p301d' binary")
	}
	f := zr.File[0]
	if f.Name != "p301d" || (f.Mode()&os.ModeSymlink) != 0 || f.FileInfo().IsDir() {
		return errors.New("invalid ZIP entry (only a single regular file named 'p301d' is allowed)")
	}
	if f.UncompressedSize64 < 256*1024 || f.UncompressedSize64 > 8*1024*1024 {
		return errors.New("uncompressed p301d size out of bounds (256 KB .. 8 MB)")
	}

	rc, err := f.Open()
	if err != nil {
		return err
	}
	var hdr [20]byte
	_, rerr := io.ReadFull(rc, hdr[:])
	_ = rc.Close()
	if rerr != nil {
		return errors.New("truncated p301d binary inside ZIP")
	}
	// Verify ELF32 Little-Endian MIPS (e_ident=7f 45 4c 46 01 01, e_machine=8)
	if string(hdr[0:4]) != "\x7fELF" || hdr[4] != 1 || hdr[5] != 1 || binary.LittleEndian.Uint16(hdr[18:20]) != 8 {
		return errors.New("p301d inside ZIP is not an ELF32 MIPS Little-Endian binary")
	}

	// Verify flash space margin on /mnt/mtd
	existingKB := 0
	if fi, err := os.Stat("/mnt/mtd/p301d.zip"); err == nil {
		existingKB = int(fi.Size() / 1024)
	}
	needKB := len(zipBytes)/1024 + 32
	freeKB := hw.MTDFreeKB()
	if freeKB >= 0 && (freeKB+existingKB) < needKB {
		return fmt.Errorf("insufficient space on /mnt/mtd (%d KB free + %d KB existing < %d KB required)", freeKB, existingKB, needKB)
	}

	// Stage and verify unzip in RAM (/tmp) before touching /mnt/mtd/p301d.zip
	if err := os.WriteFile("/tmp/p301d_ota.zip", zipBytes, 0644); err != nil {
		return err
	}
	if err := exec.Command("/bin/sh", "-c", "rm -rf /tmp/ota_test && mkdir -p /tmp/ota_test && unzip -o /tmp/p301d_ota.zip -d /tmp/ota_test >/dev/null && test -s /tmp/ota_test/p301d").Run(); err != nil {
		_ = os.RemoveAll("/tmp/ota_test")
		_ = os.Remove("/tmp/p301d_ota.zip")
		return fmt.Errorf("ZIP extraction check failed: %w", err)
	}
	_ = os.RemoveAll("/tmp/ota_test")

	// Prefer atomic rename if free flash allows 2x temporarily, otherwise replace in-place after RAM staging
	if freeKB >= needKB {
		if err := writeFileAtomic("/mnt/mtd/p301d.zip", zipBytes, 0644); err != nil {
			_ = os.Remove("/tmp/p301d_ota.zip")
			return err
		}
	} else {
		_ = os.Remove("/mnt/mtd/p301d.zip")
		if err := os.WriteFile("/mnt/mtd/p301d.zip", zipBytes, 0644); err != nil {
			_ = os.Remove("/tmp/p301d_ota.zip")
			return err
		}
	}
	_ = os.Remove("/tmp/p301d_ota.zip")
	_ = exec.Command("sync").Run()

	oldPID := os.Getpid()
	go func() {
		time.Sleep(600 * time.Millisecond)
		script := fmt.Sprintf(
			"if rm -rf /tmp/p301d_new && mkdir -p /tmp/p301d_new && unzip -o /mnt/mtd/p301d.zip -d /tmp/p301d_new >/dev/null && chmod +x /tmp/p301d_new/p301d && mv -f /tmp/p301d_new/p301d /tmp/p301d && rm -rf /tmp/p301d_new; then kill %d 2>/dev/null; sleep 1; exec /tmp/p301d >/tmp/p301d.log 2>&1; fi",
			oldPID,
		)
		c := exec.Command("/bin/sh", "-c", script)
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		_ = c.Start()
	}()
	return nil
}

func (a *App) loadConfig() {
	a.cfg = defaultConfig()
	if b, err := os.ReadFile(cfgPath); err == nil {
		_ = json.Unmarshal(b, &a.cfg)
	}
	if a.cfg.MQTTPort == 0 {
		a.cfg.MQTTPort = 1883
	}
	if a.cfg.MQTTPrefix == "" {
		a.cfg.MQTTPrefix = "open_p301201"
	}
	if a.cfg.NightMode == "" {
		a.cfg.NightMode = "auto"
	}
	if a.cfg.NightThreshold == 0 {
		a.cfg.NightThreshold = 300
	}
	if a.cfg.DayThreshold == 0 {
		a.cfg.DayThreshold = 900
	}
	if a.cfg.CallSound == "" {
		a.cfg.CallSound = defaultCallSound
	}
	if a.cfg.BarkSensitivity == "" {
		a.cfg.BarkSensitivity = "medium"
	}
	if a.cfg.RandomPanMaxOffset < 15 || a.cfg.RandomPanMaxOffset > 135 {
		a.cfg.RandomPanMaxOffset = 45
	}
	if a.cfg.ThrowDelayMinSec < 0 {
		a.cfg.ThrowDelayMinSec = 0
	} else if a.cfg.ThrowDelayMinSec > 30 {
		a.cfg.ThrowDelayMinSec = 30
	}
	if a.cfg.ThrowDelayMaxSec < a.cfg.ThrowDelayMinSec {
		a.cfg.ThrowDelayMaxSec = a.cfg.ThrowDelayMinSec
	} else if a.cfg.ThrowDelayMaxSec > 30 {
		a.cfg.ThrowDelayMaxSec = 30
	}
	if b, err := os.ReadFile(statePath); err == nil {
		_ = json.Unmarshal(b, &a.state)
	}
	a.rolloverDateLocked()
}

func (a *App) saveConfigLocked() error {
	b, err := json.MarshalIndent(a.cfg, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(cfgPath, b, 0600)
}

func (a *App) saveStateLocked() {
	b, _ := json.Marshal(a.state)
	_ = writeFileAtomic(statePath, b, 0644)
}

func (a *App) rolloverDateLocked() {
	today := time.Now().Format("2006-01-02")
	// Avoid resetting daily counter while system clock is still on offline boot fallback (2026-01-01)
	if today == "2026-01-01" || (a.state.Date != "" && today < a.state.Date) {
		return
	}
	if a.state.Date != today {
		a.state.Date = today
		a.state.TodayThrows = 0
		a.state.TodayBarks = 0
		a.saveStateLocked()
	}
}

func (a *App) restartMQTT() {
	a.mu.Lock()
	if a.mq != nil {
		a.mq.Stop()
		a.mq = nil
	}
	cfg := a.cfg
	a.mu.Unlock()

	if cfg.MQTTHost == "" {
		return
	}
	pref := cfg.MQTTPrefix
	cli := mqtt.New(mqtt.Config{
		Host:      cfg.MQTTHost,
		Port:      cfg.MQTTPort,
		User:      cfg.MQTTUser,
		Pass:      cfg.MQTTPass,
		ClientID:  pref,
		WillTopic: pref + "/availability",
		WillMsg:   "offline",
		KeepAlive: 30,
	}, func() {
		log.Printf("MQTT connected to %s:%d", cfg.MQTTHost, cfg.MQTTPort)
		a.onMQTTConnect()
	}, func(topic, payload string) {
		a.onMQTTMessage(topic, payload)
	})

	a.mu.Lock()
	a.mq = cli
	a.mu.Unlock()
	cli.Start()
}

func (a *App) pub(subtopic, payload string, retain bool) {
	a.mu.Lock()
	mq := a.mq
	pref := a.cfg.MQTTPrefix
	a.mu.Unlock()
	if mq != nil && mq.IsConnected() {
		_ = mq.Publish(pref+"/"+subtopic, payload, retain)
	}
}

func (a *App) onMQTTConnect() {
	a.mu.Lock()
	mq := a.mq
	pref := a.cfg.MQTTPrefix
	disc := a.cfg.HADiscovery
	a.mu.Unlock()
	if mq == nil {
		return
	}
	_ = mq.Publish(pref+"/availability", "online", true)
	_ = mq.Subscribe(pref + "/cmd/#")
	if disc {
		a.publishHADiscovery()
	}
	a.publishAllState()
}

func (a *App) publishHADiscovery() {
	a.mu.Lock()
	mq := a.mq
	pref := a.cfg.MQTTPrefix
	ip := a.localIP
	mcuVer := a.mcu.Status().Version
	a.mu.Unlock()
	if mq == nil {
		return
	}
	if mcuVer == "" {
		mcuVer = "local"
	}

	dev := map[string]any{
		"identifiers":       []string{"open_p301201_" + pref},
		"name":              "Open-P301201 Pet Camera",
		"manufacturer":      "Open-P301201",
		"model":             "P301201",
		"sw_version":        fwVersion + " / MCU " + mcuVer,
		"configuration_url": fmt.Sprintf("http://%s:8080", ip),
	}
	avail := pref + "/availability"

	reg := func(comp, id, name string, extra map[string]any) {
		m := map[string]any{
			"name":               name,
			"unique_id":          pref + "_" + id,
			"availability_topic": avail,
			"device":             dev,
		}
		for k, v := range extra {
			m[k] = v
		}
		b, _ := json.Marshal(m)
		_ = mq.Publish(fmt.Sprintf("homeassistant/%s/%s/%s/config", comp, pref, id), string(b), true)
	}

	reg("button", "throw_1", "Throw 1 Treat", map[string]any{
		"command_topic": pref + "/cmd/throw_1",
		"icon":          "mdi:paw",
	})
	reg("button", "throw_custom", "Throw Treats", map[string]any{
		"command_topic": pref + "/cmd/throw",
		"icon":          "mdi:food-drumstick",
	})
	reg("number", "throw_count", "Treat Count", map[string]any{
		"command_topic": pref + "/cmd/throw_count",
		"state_topic":   pref + "/state/throw_count",
		"min":           1,
		"max":           5,
		"step":          1,
		"mode":          "box",
		"icon":          "mdi:counter",
	})
	reg("number", "ptz_angle", "PTZ Angle", map[string]any{
		"command_topic":       pref + "/cmd/ptz_angle",
		"state_topic":         pref + "/state/ptz_angle",
		"min":                 0,
		"max":                 270,
		"step":                1,
		"unit_of_measurement": "°",
		"icon":                "mdi:pan-horizontal",
	})
	reg("button", "ptz_left", "PTZ Left", map[string]any{
		"command_topic": pref + "/cmd/ptz_left",
		"icon":          "mdi:arrow-left-bold",
	})
	reg("button", "ptz_right", "PTZ Right", map[string]any{
		"command_topic": pref + "/cmd/ptz_right",
		"icon":          "mdi:arrow-right-bold",
	})
	reg("button", "ptz_stop", "PTZ Stop", map[string]any{
		"command_topic": pref + "/cmd/ptz_stop",
		"icon":          "mdi:stop",
	})
	reg("button", "ptz_center", "PTZ Center (135°)", map[string]any{
		"command_topic": pref + "/cmd/ptz_center",
		"icon":          "mdi:crosshairs-gps",
	})
	reg("button", "call_pet", "Play Call Sound", map[string]any{
		"command_topic": pref + "/cmd/call_pet",
		"icon":          "mdi:volume-high",
	})
	reg("select", "night_mode", "Night Vision", map[string]any{
		"command_topic": pref + "/cmd/night_mode",
		"state_topic":   pref + "/state/night_mode",
		"options":       []string{"auto", "day", "night"},
		"icon":          "mdi:weather-night",
	})
	reg("switch", "status_led", "Status LED", map[string]any{
		"command_topic": pref + "/cmd/status_led",
		"state_topic":   pref + "/state/status_led",
		"payload_on":    "ON",
		"payload_off":   "OFF",
		"icon":          "mdi:led-on",
	})
	reg("switch", "throw_sound", "Pre-Throw Sound", map[string]any{
		"command_topic": pref + "/cmd/throw_sound",
		"state_topic":   pref + "/state/throw_sound",
		"payload_on":    "ON",
		"payload_off":   "OFF",
		"icon":          "mdi:bell-ring",
	})
	reg("select", "call_sound", "Call Sound", map[string]any{
		"command_topic": pref + "/cmd/call_sound",
		"state_topic":   pref + "/state/call_sound",
		"options":       hw.ListSounds(),
		"icon":          "mdi:music-note",
	})
	reg("binary_sensor", "food_cover", "Food Lid", map[string]any{
		"state_topic":  pref + "/state/food_cover",
		"device_class": "opening",
		"payload_on":   "ON",
		"payload_off":  "OFF",
	})
	reg("binary_sensor", "lens_cover", "Lens Cover Closed", map[string]any{
		"state_topic":  pref + "/state/lens_cover",
		"device_class": "safety",
		"payload_on":   "ON",
		"payload_off":  "OFF",
	})
	reg("sensor", "light_adc", "Ambient Light (ADC)", map[string]any{
		"state_topic": pref + "/state/light_adc",
		"icon":        "mdi:brightness-6",
	})
	reg("sensor", "today_throws", "Treats Today", map[string]any{
		"state_topic": pref + "/state/today_throws",
		"icon":        "mdi:bowl-mix",
	})
	reg("sensor", "last_throw", "Last Throw", map[string]any{
		"state_topic": pref + "/state/last_throw",
		"icon":        "mdi:check-circle-outline",
	})
	reg("binary_sensor", "bark_detected", "Bark Detected", map[string]any{
		"state_topic":  pref + "/state/bark_detected",
		"device_class": "sound",
		"payload_on":   "ON",
		"payload_off":  "OFF",
	})
	reg("sensor", "today_barks", "Barks Today", map[string]any{
		"state_topic": pref + "/state/today_barks",
		"icon":        "mdi:dog",
	})
	reg("switch", "bark_detection", "Bark Detection", map[string]any{
		"command_topic": pref + "/cmd/bark_detection",
		"state_topic":   pref + "/state/bark_detection",
		"payload_on":    "ON",
		"payload_off":   "OFF",
		"icon":          "mdi:microphone-message",
	})
	reg("select", "bark_sensitivity", "Bark Sensitivity", map[string]any{
		"command_topic": pref + "/cmd/bark_sensitivity",
		"state_topic":   pref + "/state/bark_sensitivity",
		"options":       []string{"low", "medium", "high"},
		"icon":          "mdi:tune",
	})
	reg("switch", "random_pan_enabled", "Random Pan on Multi-Throw", map[string]any{
		"command_topic": pref + "/cmd/random_pan_enabled",
		"state_topic":   pref + "/state/random_pan_enabled",
		"payload_on":    "ON",
		"payload_off":   "OFF",
		"icon":          "mdi:shuffle-variant",
	})
	reg("number", "random_pan_max_offset", "Random Pan Max Offset", map[string]any{
		"command_topic":       pref + "/cmd/random_pan_max_offset",
		"state_topic":         pref + "/state/random_pan_max_offset",
		"min":                 15,
		"max":                 135,
		"step":                5,
		"unit_of_measurement": "°",
		"icon":                "mdi:angle-acute",
	})
	reg("switch", "random_pan_return", "Return to Initial Angle", map[string]any{
		"command_topic": pref + "/cmd/random_pan_return",
		"state_topic":   pref + "/state/random_pan_return",
		"payload_on":    "ON",
		"payload_off":   "OFF",
		"icon":          "mdi:restore",
	})
	reg("number", "throw_delay_min", "Multi-Throw Min Delay", map[string]any{
		"command_topic":       pref + "/cmd/throw_delay_min",
		"state_topic":         pref + "/state/throw_delay_min",
		"min":                 0,
		"max":                 30,
		"step":                1,
		"unit_of_measurement": "s",
		"mode":                "box",
		"icon":                "mdi:timer-outline",
	})
	reg("number", "throw_delay_max", "Multi-Throw Max Delay", map[string]any{
		"command_topic":       pref + "/cmd/throw_delay_max",
		"state_topic":         pref + "/state/throw_delay_max",
		"min":                 0,
		"max":                 30,
		"step":                1,
		"unit_of_measurement": "s",
		"mode":                "box",
		"icon":                "mdi:timer-sand",
	})
}

func (a *App) publishAllState() {
	s := a.getSnapshot()
	boolStr := func(b bool) string {
		if b {
			return "ON"
		}
		return "OFF"
	}
	a.mu.Lock()
	tc := a.throwCount
	a.mu.Unlock()
	a.pub("state/throw_count", strconv.Itoa(tc), true)
	a.pub("state/ptz_angle", fmt.Sprintf("%.0f", s.PTZAngle), true)
	a.pub("state/night_mode", s.NightMode, true)
	a.pub("state/status_led", boolStr(s.StatusLED), true)
	a.pub("state/throw_sound", boolStr(s.ThrowSoundEnabled), true)
	a.pub("state/call_sound", s.CallSound, true)
	a.pub("state/food_cover", boolStr(s.FoodCoverOpen), true)
	a.pub("state/lens_cover", boolStr(s.LensCoverClosed), true)
	a.pub("state/light_adc", strconv.Itoa(s.LightADC), false)
	a.pub("state/today_throws", strconv.Itoa(s.TodayThrows), true)
	a.pub("state/last_throw", s.LastThrowResult, true)
	a.pub("state/bark_detected", boolStr(s.BarkDetected), false)
	a.pub("state/today_barks", strconv.Itoa(s.TodayBarks), true)
	a.pub("state/bark_detection", boolStr(s.BarkEnabled), true)
	a.pub("state/bark_sensitivity", s.BarkSensitivity, true)
	a.pub("state/random_pan_enabled", boolStr(s.RandomPanEnabled), true)
	a.pub("state/random_pan_max_offset", strconv.Itoa(s.RandomPanMaxOffset), true)
	a.pub("state/random_pan_return", boolStr(s.RandomPanReturn), true)
	a.pub("state/throw_delay_min", strconv.Itoa(s.ThrowDelayMinSec), true)
	a.pub("state/throw_delay_max", strconv.Itoa(s.ThrowDelayMaxSec), true)
	if a.esp != nil {
		a.esp.BroadcastState()
	}
}

func (a *App) onMQTTMessage(topic, payload string) {
	a.mu.Lock()
	pref := a.cfg.MQTTPrefix
	a.mu.Unlock()
	sub := strings.TrimPrefix(topic, pref+"/cmd/")
	log.Printf("MQTT cmd %s = %q", sub, payload)

	switch sub {
	case "throw_1":
		a.doThrow(1)
	case "throw":
		a.mu.Lock()
		n := a.throwCount
		a.mu.Unlock()
		if v, err := strconv.Atoi(strings.TrimSpace(payload)); err == nil && v >= 1 && v <= 5 {
			n = v
		}
		a.doThrow(n)
	case "throw_count":
		if v, err := strconv.Atoi(strings.TrimSpace(payload)); err == nil && v >= 1 && v <= 5 {
			a.mu.Lock()
			a.throwCount = v
			a.mu.Unlock()
			a.pub("state/throw_count", strconv.Itoa(v), true)
		}
	case "ptz_angle":
		if v, err := strconv.ParseFloat(strings.TrimSpace(payload), 64); err == nil {
			_ = a.mcu.SetPTZAngle(v)
		}
	case "ptz_left":
		_ = a.ptzAction("left", 0)
	case "ptz_right":
		_ = a.ptzAction("right", 0)
	case "ptz_stop":
		_ = a.ptzAction("stop", 0)
	case "ptz_center":
		_ = a.ptzAction("angle", 135)
	case "call_pet":
		_ = a.playCallSound()
	case "night_mode":
		a.setNightMode(strings.ToLower(strings.TrimSpace(payload)))
	case "status_led":
		on := strings.EqualFold(strings.TrimSpace(payload), "ON") || strings.TrimSpace(payload) == "1" || strings.EqualFold(strings.TrimSpace(payload), "true")
		a.setLED(on)
	case "throw_sound":
		on := strings.EqualFold(strings.TrimSpace(payload), "ON") || strings.TrimSpace(payload) == "1" || strings.EqualFold(strings.TrimSpace(payload), "true")
		a.setThrowSound(on)
	case "call_sound":
		a.setCallSound(strings.TrimSpace(payload))
	case "bark_detection":
		on := strings.EqualFold(strings.TrimSpace(payload), "ON") || strings.TrimSpace(payload) == "1" || strings.EqualFold(strings.TrimSpace(payload), "true")
		a.setBarkSettings(on, "")
	case "bark_sensitivity":
		a.setBarkSettings(a.getBarkEnabled(), strings.TrimSpace(payload))
	case "random_pan_enabled":
		on := strings.EqualFold(strings.TrimSpace(payload), "ON") || strings.TrimSpace(payload) == "1" || strings.EqualFold(strings.TrimSpace(payload), "true")
		a.setThrowSettings(on, 0, nil, -1, -1)
	case "random_pan_max_offset":
		if n, err := strconv.Atoi(strings.TrimSpace(payload)); err == nil {
			a.setThrowSettings(a.getRandomPanEnabled(), n, nil, -1, -1)
		}
	case "random_pan_return":
		on := strings.EqualFold(strings.TrimSpace(payload), "ON") || strings.TrimSpace(payload) == "1" || strings.EqualFold(strings.TrimSpace(payload), "true")
		a.setThrowSettings(a.getRandomPanEnabled(), 0, &on, -1, -1)
	case "throw_delay_min":
		if n, err := strconv.Atoi(strings.TrimSpace(payload)); err == nil {
			a.setThrowSettings(a.getRandomPanEnabled(), 0, nil, n, -1)
		}
	case "throw_delay_max":
		if n, err := strconv.Atoi(strings.TrimSpace(payload)); err == nil {
			a.setThrowSettings(a.getRandomPanEnabled(), 0, nil, -1, n)
		}
	}
}

func (a *App) muteBark(d time.Duration) {
	if a.barkMon != nil {
		a.barkMon.MuteFor(d)
	}
}

func (a *App) getBarkEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.BarkEnabled
}

func (a *App) getRandomPanEnabled() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.cfg.RandomPanEnabled
}

func (a *App) setBarkSettings(enabled bool, sensitivity string) {
	a.mu.Lock()
	a.cfg.BarkEnabled = enabled
	s := strings.ToLower(strings.TrimSpace(sensitivity))
	if s == "low" || s == "medium" || s == "high" {
		a.cfg.BarkSensitivity = s
	}
	sens := a.cfg.BarkSensitivity
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	if a.barkMon != nil {
		a.barkMon.SetSensitivity(sens)
		a.barkMon.SetEnabled(enabled)
	}
	a.publishAllState()
}

func (a *App) setThrowSettings(randomPan bool, maxOffset int, returnInit *bool, delayMin, delayMax int) {
	a.mu.Lock()
	a.cfg.RandomPanEnabled = randomPan
	if maxOffset >= 15 && maxOffset <= 135 {
		a.cfg.RandomPanMaxOffset = maxOffset
	}
	if returnInit != nil {
		a.cfg.RandomPanReturn = *returnInit
	}
	if delayMin >= 0 && delayMin <= 30 {
		a.cfg.ThrowDelayMinSec = delayMin
		if a.cfg.ThrowDelayMaxSec < delayMin {
			a.cfg.ThrowDelayMaxSec = delayMin
		}
	}
	if delayMax >= 0 && delayMax <= 30 {
		a.cfg.ThrowDelayMaxSec = delayMax
		if a.cfg.ThrowDelayMinSec > delayMax {
			a.cfg.ThrowDelayMinSec = delayMax
		}
	}
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	a.publishAllState()
}

func (a *App) cancelThrow() {
	a.mu.Lock()
	ch := a.throwCancelCh
	a.throwCancelCh = nil
	a.mu.Unlock()
	if ch != nil {
		close(ch)
	}
}

func (a *App) onBarkDetected() {
	log.Println("Bark detected!")
	a.mu.Lock()
	a.rolloverDateLocked()
	a.state.TodayBarks++
	a.saveStateLocked()
	a.barkActiveUntil = time.Now().Add(15 * time.Second)
	a.mu.Unlock()
	a.publishAllState()
	go func() {
		time.Sleep(15200 * time.Millisecond)
		a.publishAllState()
	}()
}

func (a *App) playCallSound() error {
	a.muteBark(4 * time.Second)
	a.mu.Lock()
	snd := a.cfg.CallSound
	a.mu.Unlock()
	return a.hw.PlaySound(snd)
}

func (a *App) setThrowSound(enabled bool) {
	a.mu.Lock()
	a.cfg.ThrowSoundEnabled = enabled
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	a.publishAllState()
}

func (a *App) setCallSound(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	a.mu.Lock()
	a.cfg.CallSound = name
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	a.publishAllState()
}

func (a *App) doThrow(count int) (bool, string) {
	if !a.throwMu.TryLock() {
		return false, "throw already in progress"
	}

	// Same 1..5 bounds as the MCU so the daily counter matches what was actually thrown
	if count < 1 {
		count = 1
	} else if count > 5 {
		count = 5
	}
	// Check food cover before ringing call chime
	if a.mcu.CheckFoodCoverOpen() {
		a.throwMu.Unlock()
		a.mu.Lock()
		a.lastResult = "food cover is open"
		a.mu.Unlock()
		a.publishAllState()
		return false, "food cover is open"
	}

	a.mu.Lock()
	playBefore := a.cfg.ThrowSoundEnabled
	randomPan := a.cfg.RandomPanEnabled
	maxOffset := a.cfg.RandomPanMaxOffset
	returnInit := a.cfg.RandomPanReturn
	delayMin := a.cfg.ThrowDelayMinSec
	delayMax := a.cfg.ThrowDelayMaxSec
	a.mu.Unlock()

	// Fast synchronous path: single treat, or multi-treat with neither random pan nor delay
	if count == 1 || (!randomPan && delayMin == 0 && delayMax == 0) {
		defer a.throwMu.Unlock()
		a.muteBark(time.Duration(4+count*2) * time.Second)
		if playBefore {
			if err := a.playCallSound(); err != nil {
				log.Printf("Pre-throw sound warning: %v", err)
			}
			time.Sleep(300 * time.Millisecond)
		}
		ok, err := a.mcu.Throw(count)
		res := "ok"
		if err != nil {
			res = err.Error()
		} else if !ok {
			res = "fail"
		}
		a.mu.Lock()
		a.rolloverDateLocked()
		if ok {
			a.state.TodayThrows += count
			a.saveStateLocked()
		}
		a.lastResult = res
		a.mu.Unlock()
		a.publishAllState()
		return ok, res
	}

	// Async multi-throw path (random pan and/or configurable inter-throw delay)
	cancelCh := make(chan struct{})
	a.mu.Lock()
	a.throwActive = true
	a.throwCancelCh = cancelCh
	a.lastResult = fmt.Sprintf("throwing 1/%d", count)
	a.mu.Unlock()
	a.publishAllState()

	go func() {
		defer func() {
			a.mu.Lock()
			a.throwActive = false
			if a.throwCancelCh == cancelCh {
				a.throwCancelCh = nil
			}
			a.mu.Unlock()
			a.throwMu.Unlock()
			a.publishAllState()
		}()

		isCancelled := func() bool {
			select {
			case <-cancelCh:
				return true
			default:
				return false
			}
		}

		if playBefore {
			if err := a.playCallSound(); err != nil {
				log.Printf("Pre-throw sound warning: %v", err)
			}
			select {
			case <-time.After(300 * time.Millisecond):
			case <-cancelCh:
				a.mu.Lock()
				a.lastResult = "cancelled"
				a.mu.Unlock()
				return
			}
		}

		var startAngle float64
		var targets []float64
		if randomPan {
			startAngle = a.mcu.PollQuickPTZ().PTZAngle
			targets = hw.GenerateSpreadAngles(startAngle, maxOffset, count)
		}

		lastRes := "ok"
		for i := 0; i < count; i++ {
			if isCancelled() {
				lastRes = "cancelled"
				break
			}
			a.mu.Lock()
			a.lastResult = fmt.Sprintf("throwing %d/%d", i+1, count)
			a.mu.Unlock()
			a.publishAllState()

			if randomPan && i < len(targets) {
				a.muteBark(6 * time.Second)
				if err := a.mcu.SetPTZAngle(targets[i]); err == nil {
					a.mcu.WaitPTZSettled(targets[i], 5*time.Second, func(_ mcu.Status) {
						a.publishAllState()
					})
					time.Sleep(180 * time.Millisecond)
				}
				if isCancelled() {
					lastRes = "cancelled"
					break
				}
			}

			a.muteBark(5 * time.Second)
			ok, err := a.mcu.Throw(1)
			if err != nil {
				lastRes = err.Error()
				break
			}
			if !ok {
				lastRes = "fail"
				break
			}
			a.mu.Lock()
			a.rolloverDateLocked()
			a.state.TodayThrows++
			a.saveStateLocked()
			a.mu.Unlock()
			a.publishAllState()

			// Configurable (fixed or random) pause between throws
			if i < count-1 && (delayMin > 0 || delayMax > 0) {
				d := hw.PickThrowDelay(delayMin, delayMax)
				if d > 0 {
					waitSec := int((d + 500*time.Millisecond) / time.Second)
					if waitSec < 1 {
						waitSec = 1
					}
					a.mu.Lock()
					a.lastResult = fmt.Sprintf("waiting %ds (%d/%d)", waitSec, i+1, count)
					a.mu.Unlock()
					a.publishAllState()
					select {
					case <-time.After(d):
					case <-cancelCh:
						lastRes = "cancelled"
					}
					if lastRes == "cancelled" {
						break
					}
				}
			}
		}

		if randomPan && returnInit {
			a.muteBark(6 * time.Second)
			if err := a.mcu.SetPTZAngle(startAngle); err == nil {
				a.mcu.WaitPTZSettled(startAngle, 5*time.Second, func(_ mcu.Status) {
					a.publishAllState()
				})
			}
		}

		a.mu.Lock()
		a.lastResult = lastRes
		a.mu.Unlock()
	}()

	return true, "started"
}

func (a *App) setNightMode(mode string) {
	if mode != "auto" && mode != "day" && mode != "night" {
		return
	}
	a.mu.Lock()
	a.cfg.NightMode = mode
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	if mode == "night" {
		a.hw.SetNightMode(true)
	} else if mode == "day" {
		a.hw.SetNightMode(false)
	}
	a.publishAllState()
}

func (a *App) setLED(on bool) {
	a.mu.Lock()
	a.cfg.StatusLED = on
	_ = a.saveConfigLocked()
	a.mu.Unlock()
	a.hw.SetStatusLED(on)
	a.publishAllState()
}

func (a *App) getSnapshot() web.StatusSnapshot {
	ms := a.mcu.Status()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rolloverDateLocked()
	mqConn := a.mq != nil && a.mq.IsConnected()
	espCnt := 0
	if a.esp != nil {
		espCnt = a.esp.ClientCount()
	}
	ip := a.localIP
	rtspMain := fmt.Sprintf("rtsp://%s:554/ch0", ip)
	rtspSub := fmt.Sprintf("rtsp://%s:554/ch1", ip)
	if a.cfg.RTSPAuthEnabled && a.cfg.RTSPUser != "" && a.cfg.RTSPPass != "" {
		rtspMain = fmt.Sprintf("rtsp://%s:%s@%s:554/ch0", a.cfg.RTSPUser, a.cfg.RTSPPass, ip)
		rtspSub = fmt.Sprintf("rtsp://%s:%s@%s:554/ch1", a.cfg.RTSPUser, a.cfg.RTSPPass, ip)
	}
	return web.StatusSnapshot{
		MCUVersion:          ms.Version,
		MCUConnected:        ms.Connected,
		FoodCoverOpen:       ms.FoodCover,
		LensCoverClosed:     a.lastLensCov,
		PTZAngle:            ms.PTZAngle,
		PTZMoving:           ms.PTZMoving,
		LightADC:            a.lastLightADC,
		NightMode:           a.cfg.NightMode,
		IsNight:             a.hw.IsNight(),
		StatusLED:           a.cfg.StatusLED,
		TodayThrows:         a.state.TodayThrows,
		LastThrowResult:     a.lastResult,
		MQTTConnected:       mqConn,
		ESPHomeClients:      espCnt,
		ThrowSoundEnabled:   a.cfg.ThrowSoundEnabled,
		CallSound:           a.cfg.CallSound,
		AvailableSounds:     hw.ListSounds(),
		CustomSounds:        hw.ListCustomSounds(),
		ConfFreeKB:          hw.ConfFreeKB(),
		MTDFreeKB:           hw.MTDFreeKB(),
		WifiSSID:            readWifiSSID(),
		SSHRunning:          isLocalPortOpen(22),
		TelnetRunning:       isLocalPortOpen(23),
		FWVersion:           fwVersion,
		GitHubRepo:          githubRepo,
		RTSPMain:            rtspMain,
		RTSPSub:             rtspSub,
		RTSPAuthEnabled:     a.cfg.RTSPAuthEnabled,
		RTSPUser:            a.cfg.RTSPUser,
		RTSPPass:            a.cfg.RTSPPass,
		ESPHomeNoiseEnabled: a.cfg.ESPHomeNoiseEnabled,
		ESPHomeNoisePSK:     a.cfg.ESPHomeNoisePSK,
		BarkDetected:        time.Now().Before(a.barkActiveUntil),
		TodayBarks:          a.state.TodayBarks,
		BarkEnabled:         a.cfg.BarkEnabled,
		BarkSensitivity:     a.cfg.BarkSensitivity,
		RandomPanEnabled:   a.cfg.RandomPanEnabled,
		RandomPanMaxOffset: a.cfg.RandomPanMaxOffset,
		RandomPanReturn:    a.cfg.RandomPanReturn,
		ThrowDelayMinSec:   a.cfg.ThrowDelayMinSec,
		ThrowDelayMaxSec:   a.cfg.ThrowDelayMaxSec,
		ThrowActive:        a.throwActive,
	}
}

func (a *App) getESPHomeState() esphome.State {
	s := a.getSnapshot()
	a.mu.Lock()
	tc := a.throwCount
	a.mu.Unlock()
	return esphome.State{
		MCUVersion:         s.MCUVersion,
		FoodCoverOpen:      s.FoodCoverOpen,
		LensCoverClosed:    s.LensCoverClosed,
		PTZAngle:           s.PTZAngle,
		LightADC:           s.LightADC,
		NightMode:          s.NightMode,
		StatusLED:          s.StatusLED,
		ThrowCount:         tc,
		TodayThrows:        s.TodayThrows,
		LastThrowResult:    s.LastThrowResult,
		ThrowSoundEnabled:  s.ThrowSoundEnabled,
		CallSound:          s.CallSound,
		AvailableSounds:    s.AvailableSounds,
		BarkDetected:       s.BarkDetected,
		TodayBarks:         s.TodayBarks,
		BarkEnabled:        s.BarkEnabled,
		BarkSensitivity:    s.BarkSensitivity,
		RandomPanEnabled:   s.RandomPanEnabled,
		RandomPanMaxOffset: s.RandomPanMaxOffset,
		RandomPanReturn:    s.RandomPanReturn,
		ThrowDelayMinSec:   s.ThrowDelayMinSec,
		ThrowDelayMaxSec:   s.ThrowDelayMaxSec,
	}
}

func (a *App) startPTZTracker(action string, targetAngle float64) {
	a.ptzTrackMu.Lock()
	a.ptzTrackGen++
	gen := a.ptzTrackGen
	a.ptzTrackMu.Unlock()

	isCurrent := func() bool {
		a.ptzTrackMu.Lock()
		defer a.ptzTrackMu.Unlock()
		return a.ptzTrackGen == gen
	}

	go func() {
		if action == "stop" {
			for _, d := range []time.Duration{150 * time.Millisecond, 300 * time.Millisecond} {
				time.Sleep(d)
				if !isCurrent() {
					return
				}
				a.mcu.PollQuickPTZ()
				a.publishAllState()
			}
			return
		}
		deadline := time.Now().Add(8 * time.Second)
		prevAngle := a.mcu.Status().PTZAngle
		stable := 0
		time.Sleep(200 * time.Millisecond)
		for time.Now().Before(deadline) && isCurrent() {
			a.muteBark(2 * time.Second)
			st := a.mcu.PollQuickPTZ()
			a.publishAllState()
			moved := st.PTZAngle-prevAngle > 0.4 || prevAngle-st.PTZAngle > 0.4
			prevAngle = st.PTZAngle
			if !st.PTZMoving && !moved {
				stable++
				if action == "angle" && (st.PTZAngle-targetAngle <= 2.5 && targetAngle-st.PTZAngle <= 2.5) {
					return
				}
				if stable >= 2 {
					return
				}
			} else {
				stable = 0
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
}

func (a *App) ptzAction(action string, angle float64) error {
	a.muteBark(3 * time.Second)
	var err error
	switch action {
	case "left":
		err = a.mcu.PTZLeft()
	case "right":
		err = a.mcu.PTZRight()
	case "stop":
		err = a.mcu.PTZStop()
	case "angle":
		err = a.mcu.SetPTZAngle(angle)
	default:
		return fmt.Errorf("unknown ptz action %q", action)
	}
	if err == nil {
		a.startPTZTracker(action, angle)
	}
	return err
}

func isValidRTSPField(s string, minLen, maxLen int) bool {
	if len(s) < minLen || len(s) > maxLen || hasControlChars(s) {
		return false
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '"', '\\', ';', '{', '}', '\'', ' ', '\t':
			return false
		}
	}
	return true
}

func randomAlphaNum(n int) string {
	const chars = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	_ = csprng.Read(b)
	for i := range b {
		b[i] = chars[int(b[i])%len(chars)]
	}
	return string(b)
}

func generateNoisePSKBase64() string {
	b := make([]byte, 32)
	_ = csprng.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func writePrudyntRTSPConfig(enabled bool, user, pass string, restartPrudynt bool) error {
	if enabled {
		if !isValidRTSPField(user, 1, 32) {
			return errors.New("invalid RTSP username (1..32 chars, no spaces or quotes)")
		}
		if !isValidRTSPField(pass, 6, 64) {
			return errors.New("invalid RTSP password (6..64 chars, no spaces or quotes)")
		}
	}
	src, err := os.ReadFile("/mnt/conf/prudynt.cfg")
	if err != nil {
		src, err = os.ReadFile("/mnt/mtd/prudynt.cfg")
		if err != nil {
			return fmt.Errorf("read prudynt.cfg: %w", err)
		}
	}
	var rtspLine string
	if enabled {
		rtspLine = fmt.Sprintf(`rtsp: { port: 554; name: "open-p301201"; auth_required: true; username: "%s"; password: "%s"; };`, user, pass)
	} else {
		rtspLine = `rtsp: { port: 554; name: "open-p301201"; auth_required: false; };`
	}
	lines := strings.Split(strings.TrimRight(string(src), "\n"), "\n")
	replaced := false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "rtsp:") {
			lines[i] = rtspLine
			replaced = true
			break
		}
	}
	if !replaced {
		lines = append(lines, rtspLine)
	}
	if err := writeFileAtomic("/mnt/conf/prudynt.cfg", []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		return err
	}
	_ = os.Remove("/tmp/prudynt.cfg")
	_ = os.Symlink("/mnt/conf/prudynt.cfg", "/tmp/prudynt.cfg")
	_ = exec.Command("/bin/sh", "-c", "grep -q '/mnt/mtd/prudynt.cfg' /proc/mounts || mount --bind /mnt/conf/prudynt.cfg /mnt/mtd/prudynt.cfg").Run()
	_ = exec.Command("sync").Run()
	if enabled {
		hw.SetRTSPCredentials(user, pass)
	} else {
		hw.SetRTSPCredentials("", "")
	}
	if restartPrudynt {
		restartPrudyntProc()
	}
	return nil
}

var (
	prudyntMu          sync.Mutex
	lastPrudyntRestart time.Time
)

func restartPrudyntProc() {
	prudyntMu.Lock()
	lastPrudyntRestart = time.Now()
	prudyntMu.Unlock()
	cmd := exec.Command("/bin/sh", "-c", "rm -f /tmp/snapshot.jpg /tmp/snapshot.tmp; killall prudynt 2>/dev/null; sleep 1; ulimit -s 1024; if [ -x /tmp/prudynt ]; then /tmp/prudynt >/tmp/prudynt.log 2>&1 & elif [ -x /mnt/mtd/prudynt ]; then /mnt/mtd/prudynt >/tmp/prudynt.log 2>&1 & fi")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	_ = cmd.Start()
}

// startPrudyntWatchdog monitors /tmp/snapshot.jpg using a monotonic ticker (immune to NTP jumps)
// and restarts prudynt if JPEGWorker deadlocks at boot or stops updating snapshots for 30s.
func startPrudyntWatchdog() {
	time.Sleep(12 * time.Second)
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	var lastMod time.Time
	hasSeen := false
	staleTicks := 0

	for range ticker.C {
		prudyntMu.Lock()
		sinceRestart := time.Since(lastPrudyntRestart)
		hasRestarted := !lastPrudyntRestart.IsZero()
		prudyntMu.Unlock()
		if hasRestarted && sinceRestart < 45*time.Second {
			staleTicks = 0
			continue
		}

		st, err := os.Stat("/tmp/snapshot.jpg")
		if err == nil && st.Size() > 512 && (!hasSeen || !st.ModTime().Equal(lastMod)) {
			hasSeen = true
			lastMod = st.ModTime()
			staleTicks = 0
			continue
		}

		staleTicks++
		if staleTicks >= 3 {
			log.Printf("[watchdog] /tmp/snapshot.jpg missing or stale for 30s — restarting prudynt")
			staleTicks = 0
			hasSeen = false
			restartPrudyntProc()
		}
	}
}

func (a *App) applyESPHomeNoiseLocked() {
	if a.esp == nil {
		return
	}
	if a.cfg.ESPHomeNoiseEnabled && a.cfg.ESPHomeNoisePSK != "" {
		if raw, err := base64.StdEncoding.DecodeString(a.cfg.ESPHomeNoisePSK); err == nil && len(raw) == 32 {
			a.esp.SetNoisePSK(raw)
			return
		}
	}
	a.esp.SetNoisePSK(nil)
}

func (a *App) bootstrapSecurityOnSetup() {
	a.mu.Lock()
	changed := false
	needRTSPReload := false
	if !a.cfg.ESPHomeNoiseEnabled || a.cfg.ESPHomeNoisePSK == "" {
		if a.cfg.ESPHomeNoisePSK == "" {
			a.cfg.ESPHomeNoisePSK = generateNoisePSKBase64()
		}
		a.cfg.ESPHomeNoiseEnabled = true
		a.applyESPHomeNoiseLocked()
		changed = true
	}
	if !a.cfg.RTSPAuthEnabled || a.cfg.RTSPPass == "" {
		if a.cfg.RTSPUser == "" {
			a.cfg.RTSPUser = "p301"
		}
		if a.cfg.RTSPPass == "" {
			a.cfg.RTSPPass = randomAlphaNum(16)
		}
		a.cfg.RTSPAuthEnabled = true
		needRTSPReload = true
		changed = true
	}
	u, p := a.cfg.RTSPUser, a.cfg.RTSPPass
	if changed {
		_ = a.saveConfigLocked()
	}
	mdnsR := a.mdnsResp
	a.mu.Unlock()

	if needRTSPReload {
		if err := writePrudyntRTSPConfig(true, u, p, true); err != nil {
			log.Printf("RTSP auth bootstrap warning: %v", err)
		}
	}
	if mdnsR != nil {
		mdnsR.Announce()
	}
}

func doRollback() error {
	if err := writeFileAtomic("/mnt/conf/appfs_partition_name.conf", []byte("/dev/mtdblock3\n"), 0644); err != nil {
		return err
	}
	go func() {
		time.Sleep(500 * time.Millisecond)
		_ = exec.Command("sync").Run()
		_ = exec.Command("reboot", "-f").Run()
	}()
	return nil
}

func main() {
	log.Println("Starting p301d (Open-P301201 Pet Camera Local Daemon)...")
	h := hw.Init()
	m, err := mcu.Open("/dev/ttyS0")
	if err != nil {
		log.Fatalf("Failed to open /dev/ttyS0: %v", err)
	}
	defer m.Close()

	app := &App{
		mcu:        m,
		hw:         h,
		throwCount: 1,
		lastResult: "idle",
		localIP:    getLocalIP(),
		macAddr:    getLocalMAC(),
	}
	app.loadConfig()
	h.SetStatusLED(app.cfg.StatusLED)

	// Restore local RTSP credentials if RTSP authentication is active
	if app.cfg.RTSPAuthEnabled && app.cfg.RTSPUser != "" && app.cfg.RTSPPass != "" {
		hw.SetRTSPCredentials(app.cfg.RTSPUser, app.cfg.RTSPPass)
		if _, err := os.Stat("/mnt/conf/prudynt.cfg"); err != nil {
			_ = writePrudyntRTSPConfig(true, app.cfg.RTSPUser, app.cfg.RTSPPass, true)
		}
	}

	app.auth = web.NewAuthManager(app.cfg.WebAuthHash, func(newHash string) error {
		app.mu.Lock()
		defer app.mu.Unlock()
		app.cfg.WebAuthHash = newHash
		return app.saveConfigLocked()
	}, app.bootstrapSecurityOnSetup)

	// Start ESPHome Native API (:6053) + mDNS (_esphomelib._tcp) for zero-config Home Assistant discovery
	app.esp = esphome.NewServer(esphome.DeviceMeta{
		Name:           "open-p301201",
		FriendlyName:   "Open-P301201 Pet Camera",
		MAC:            app.macAddr,
		Model:          "P301201",
		Manufacturer:   "Open-P301201",
		Version:        "2025.12.0",
		ProjectVersion: fwVersion,
		WebPort:        8080,
	}, esphome.Callbacks{
		GetState: app.getESPHomeState,
		Throw: func(n int) {
			app.doThrow(n)
		},
		SetThrowCount: func(n int) {
			app.mu.Lock()
			app.throwCount = n
			app.mu.Unlock()
			app.publishAllState()
		},
		PTZAction: func(action string, angle float64) {
			_ = app.ptzAction(action, angle)
		},
		CallPet: func() {
			_ = app.playCallSound()
		},
		SetNight:      app.setNightMode,
		SetLED:        app.setLED,
		SetThrowSound: app.setThrowSound,
		SetCallSound:  app.setCallSound,
		SetBarkEnabled: func(en bool) {
			app.setBarkSettings(en, "")
		},
		SetBarkSensitivity: func(sens string) {
			app.setBarkSettings(app.getBarkEnabled(), sens)
		},
		SetRandomPan: func(en bool) {
			app.setThrowSettings(en, 0, nil, -1, -1)
		},
		SetRandomPanOffset: func(deg int) {
			app.setThrowSettings(app.getRandomPanEnabled(), deg, nil, -1, -1)
		},
		SetRandomPanReturn: func(ret bool) {
			app.setThrowSettings(app.getRandomPanEnabled(), 0, &ret, -1, -1)
		},
		SetThrowDelayMin: func(sec int) {
			app.setThrowSettings(app.getRandomPanEnabled(), 0, nil, sec, -1)
		},
		SetThrowDelayMax: func(sec int) {
			app.setThrowSettings(app.getRandomPanEnabled(), 0, nil, -1, sec)
		},
	})
	app.barkMon = hw.NewBarkMonitor(app.cfg.BarkSensitivity, app.onBarkDetected)
	app.barkMon.SetEnabled(app.cfg.BarkEnabled)
	app.mu.Lock()
	app.applyESPHomeNoiseLocked()
	app.mu.Unlock()
	if err := app.esp.Start(":6053"); err != nil {
		log.Printf("ESPHome API start warning: %v", err)
	}

	macCompact := strings.ToLower(strings.ReplaceAll(app.macAddr, ":", ""))
	mdnsSvc := mdns.Service{
		InstanceName: "open-p301201",
		ServiceType:  "_esphomelib._tcp",
		HostName:     "open-p301201",
		Port:         6053,
		GetTXT: func() []string {
			txt := []string{
				"version=2025.12.0",
				"mac=" + macCompact,
				"friendly_name=Open-P301201 Pet Camera",
				"platform=INGENIC_T31",
				"board=open-p301201",
				"network=wifi",
			}
			if app.esp != nil && app.esp.NoiseEnabled() {
				txt = append(txt, "api_encryption=Noise_NNpsk0_25519_ChaChaPoly_SHA256")
			}
			return txt
		},
		GetIP: func() net.IP {
			ip := net.ParseIP(getLocalIP())
			if ip == nil || ip.IsUnspecified() {
				return nil
			}
			return ip
		},
	}
	if resp, err := mdns.Start(mdnsSvc); err != nil {
		log.Printf("mDNS start warning: %v", err)
	} else {
		app.mdnsResp = resp
		mdns.LogStarted(mdnsSvc, net.ParseIP(app.localIP))
	}

	// Initial hardware & MCU poll
	if ver, err := m.QueryVersion(); err == nil {
		log.Printf("Telink MCU ready: %s", ver)
	}
	m.PollStatus()
	app.lastLightADC = h.ReadLightADC()
	app.lastLensCov = h.ReadLensCoverClosed()
	if app.cfg.NightMode == "night" || (app.cfg.NightMode == "auto" && app.lastLightADC >= 0 && app.lastLightADC <= app.cfg.NightThreshold) {
		h.SetNightMode(true)
	} else {
		h.SetNightMode(false)
	}

	app.restartMQTT()

	// Background sensor & MCU polling loop (GPIOs every 3s, UART every 9s to keep PTZ instant)
	go func() {
		tk := time.NewTicker(3 * time.Second)
		defer tk.Stop()
		tick := 0
		for range tk.C {
			tick++
			ip := getLocalIP()
			if tick%3 == 0 {
				m.PollStatus()
			}
			adc := h.ReadLightADC()
			lens := h.ReadLensCoverClosed()

			app.mu.Lock()
			app.localIP = ip
			app.lastLightADC = adc
			app.lastLensCov = lens
			nm := app.cfg.NightMode
			nThr := app.cfg.NightThreshold
			dThr := app.cfg.DayThreshold
			app.mu.Unlock()

			if nm == "auto" && adc >= 0 {
				if !h.IsNight() && adc <= nThr {
					log.Printf("Auto Night ON (ADC=%d <= %d)", adc, nThr)
					h.SetNightMode(true)
				} else if h.IsNight() && adc >= dThr {
					log.Printf("Auto Night OFF (ADC=%d >= %d)", adc, dThr)
					h.SetNightMode(false)
				}
			}
			app.publishAllState()
		}
	}()

	// Physical reset button PA6 watcher (short press = throw 1 treat, 5-9.5s = reset Web UI password, >=12s = rollback mtd3)
	go func() {
		var downAt time.Time
		pressed := false
		for {
			nowPressed := h.ReadResetButtonPressed()
			if nowPressed && !pressed {
				pressed = true
				downAt = time.Now()
			} else if !nowPressed && pressed {
				pressed = false
				dur := time.Since(downAt)
				if dur >= 12*time.Second {
					log.Println("PA6 held >=12s -> rolling back to mtd3!")
					_ = doRollback()
				} else if dur >= 5*time.Second && dur < 10*time.Second {
					log.Println("PA6 held 5-9s -> resetting Web UI admin password!")
					if err := app.auth.ClearPassword(); err == nil {
						go func() { _ = h.PlaySound("training_clicker.wav") }()
					}
				} else if dur >= 150*time.Millisecond && dur < 2*time.Second {
					log.Println("PA6 short press -> throwing 1 treat!")
					go app.doThrow(1)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()

	// Watchdog: auto-recover prudynt if JPEGWorker deadlocks at boot or stops updating /tmp/snapshot.jpg
	go startPrudyntWatchdog()

	handlers := web.Handlers{
		Auth:      app.auth,
		GetStatus: app.getSnapshot,
		GetConfig: func() web.ConfigPayload {
			app.mu.Lock()
			defer app.mu.Unlock()
			return web.ConfigPayload{
				MQTTHost:       app.cfg.MQTTHost,
				MQTTPort:       app.cfg.MQTTPort,
				MQTTUser:       app.cfg.MQTTUser,
				MQTTPrefix:     app.cfg.MQTTPrefix,
				HADiscovery:    app.cfg.HADiscovery,
				NightMode:      app.cfg.NightMode,
				NightThreshold: app.cfg.NightThreshold,
				DayThreshold:   app.cfg.DayThreshold,
				StatusLED:      app.cfg.StatusLED,
			}
		},
		SaveConfig: func(p web.ConfigPayload) error {
			app.mu.Lock()
			app.cfg.MQTTHost = p.MQTTHost
			if p.MQTTPort > 0 {
				app.cfg.MQTTPort = p.MQTTPort
			}
			app.cfg.MQTTUser = p.MQTTUser
			if p.MQTTPass != "" {
				app.cfg.MQTTPass = p.MQTTPass
			}
			if p.MQTTPrefix != "" {
				app.cfg.MQTTPrefix = p.MQTTPrefix
			}
			app.cfg.HADiscovery = p.HADiscovery
			err := app.saveConfigLocked()
			app.mu.Unlock()
			if err == nil {
				app.restartMQTT()
			}
			return err
		},
		SaveWiFi: saveWiFiConfig,
		SaveSSH:  saveSSHConfig,
		SaveRTSP: func(enabled bool, user, pass string) error {
			user = strings.TrimSpace(user)
			app.mu.Lock()
			if enabled {
				if user == "" {
					user = app.cfg.RTSPUser
				}
				if user == "" {
					user = "p301"
				}
				if pass == "" {
					pass = app.cfg.RTSPPass
				}
				if pass == "" {
					pass = randomAlphaNum(16)
				}
			}
			app.mu.Unlock()
			if err := writePrudyntRTSPConfig(enabled, user, pass, true); err != nil {
				return err
			}
			app.mu.Lock()
			app.cfg.RTSPAuthEnabled = enabled
			if enabled {
				app.cfg.RTSPUser = user
				app.cfg.RTSPPass = pass
			}
			err := app.saveConfigLocked()
			app.mu.Unlock()
			return err
		},
		SaveESPHome: func(enabled bool, regenerate bool) (string, error) {
			app.mu.Lock()
			app.cfg.ESPHomeNoiseEnabled = enabled
			if enabled && (regenerate || app.cfg.ESPHomeNoisePSK == "") {
				app.cfg.ESPHomeNoisePSK = generateNoisePSKBase64()
			}
			app.applyESPHomeNoiseLocked()
			psk := app.cfg.ESPHomeNoisePSK
			err := app.saveConfigLocked()
			mdnsR := app.mdnsResp
			app.mu.Unlock()
			if mdnsR != nil {
				mdnsR.Announce()
			}
			return psk, err
		},
		SaveBark: app.setBarkSettings,
		SaveThrowSettings: func(randomPan bool, maxOffset int, returnInit bool, delayMin, delayMax int) {
			app.setThrowSettings(randomPan, maxOffset, &returnInit, delayMin, delayMax)
		},
		ApplyOTA:    applyLocalOTA,
		Throw:       app.doThrow,
		CancelThrow: app.cancelThrow,
		PTZAction: app.ptzAction,
		SetNight:  app.setNightMode,
		SetLED:    app.setLED,
		SetSound: func(enabled bool, callSound string) {
			app.mu.Lock()
			app.cfg.ThrowSoundEnabled = enabled
			if strings.TrimSpace(callSound) != "" {
				app.cfg.CallSound = strings.TrimSpace(callSound)
			}
			_ = app.saveConfigLocked()
			app.mu.Unlock()
			app.publishAllState()
		},
		UploadSound: func(name string, wav []byte) (string, error) {
			saved, err := hw.SaveCustomSound(name, wav)
			if err != nil {
				return "", err
			}
			app.setCallSound(saved)
			app.publishHADiscovery()
			return saved, nil
		},
		RecordSound: func(name string, seconds int) (string, error) {
			app.muteBark(time.Duration(seconds+3) * time.Second)
			saved, err := hw.RecordFromCameraMic(name, seconds)
			if err != nil {
				return "", err
			}
			app.setCallSound(saved)
			app.publishHADiscovery()
			return saved, nil
		},
		DeleteSound: func(name string) error {
			if err := hw.DeleteCustomSound(name); err != nil {
				return err
			}
			app.mu.Lock()
			if app.cfg.CallSound == name {
				app.cfg.CallSound = defaultCallSound
				_ = app.saveConfigLocked()
			}
			app.mu.Unlock()
			app.publishHADiscovery()
			app.publishAllState()
			return nil
		},
		CallPet:  app.playCallSound,
		Rollback: doRollback,
	}

	log.Printf("Web UI listening on http://%s:8080", app.localIP)
	log.Fatal(web.Start(":8080", handlers))
}
