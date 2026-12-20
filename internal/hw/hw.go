//go:build linux

package hw

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// Open-P301201 Pet Camera (P301201 / Ingenic T31N) verified GPIO pinout
const (
	GpioResetBtn = 6  // PA06 input
	GpioMcuReset = 7  // PA07 output active high
	GpioLed0     = 8  // PA08 output
	GpioLedBlue  = 9  // PA09 output
	GpioLedWifiB = 16 // PA16 output
	GpioLedWifiA = 17 // PA17 output
	GpioIrcutP   = 49 // PB17 output 150ms pulse
	GpioIrcutN   = 50 // PB18 output 150ms pulse
	GpioLensCov  = 53 // PB21 input active low (sysfs gpio53)
	GpioIrLed    = 57 // PB25 output
	GpioSpeaker  = 63 // PB31 output active high (managed by audio.ko spk_gpio=63 when loaded)
)

// Ingenic T31 /dev/dsp ioctls (OSS + Ingenic audio.ko V20 extensions)
const (
	sndctlDspSpeed       = 0xc0045002 // SOUND_PCM_WRITE_RATE
	sndctlDspSetfmt      = 0xc0045005 // SNDCTL_DSP_SETFMT
	sndctlDspChan        = 0xc0045006 // SOUND_PCM_WRITE_CHANNELS
	sndctlExtEnableAo    = 0x40045066 // enable AO replay stream (arg = 1)
	sndctlExtDisableAo   = 0x40045067 // disable AO replay stream (arg = 1)
	sndctlExtSetAoStream = 0x40085069 // send AO PCM frame struct{ptr, size}
	afmtS16LE            = 0x10
)

type Hardware struct {
	mu            sync.Mutex
	audioMu       sync.Mutex
	isNight       bool
	manualSpkGpio bool
}

func Init() *Hardware {
	h := &Hardware{}
	for _, pin := range []int{GpioLed0, GpioLedBlue, GpioLedWifiA, GpioLedWifiB, GpioIrcutP, GpioIrcutN, GpioIrLed} {
		exportGPIO(pin, "out")
	}
	exportGPIO(GpioResetBtn, "in")
	exportGPIO(GpioLensCov, "in")

	// Only claim GpioSpeaker via sysfs if audio.ko did NOT claim it via spk_gpio=63
	if !kernelOwnsSpeakerGPIO() {
		if exportGPIO(GpioSpeaker, "out") {
			h.manualSpkGpio = true
		}
	}
	return h
}

func kernelOwnsSpeakerGPIO() bool {
	if b, err := os.ReadFile("/sys/module/audio/parameters/spk_gpio"); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && v >= 0 {
			return true
		}
	}
	return false
}

func exportGPIO(pin int, dir string) bool {
	dirPath := fmt.Sprintf("/sys/class/gpio/gpio%d/direction", pin)
	if _, err := os.Stat(dirPath); err != nil {
		if err := os.WriteFile("/sys/class/gpio/export", []byte(strconv.Itoa(pin)), 0644); err != nil {
			return false
		}
	}
	return os.WriteFile(dirPath, []byte(dir), 0644) == nil
}

func setGPIO(pin int, high bool) {
	val := "0"
	if high {
		val = "1"
	}
	_ = os.WriteFile(fmt.Sprintf("/sys/class/gpio/gpio%d/value", pin), []byte(val), 0644)
}

func getGPIO(pin int) int {
	b, err := os.ReadFile(fmt.Sprintf("/sys/class/gpio/gpio%d/value", pin))
	if err != nil {
		return -1
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return -1
	}
	return v
}

// ReadLensCoverClosed returns true when magnetic lens shutter (PB21 / gpio53, active low) is closed.
func (h *Hardware) ReadLensCoverClosed() bool {
	return getGPIO(GpioLensCov) == 0
}

// ReadResetButtonPressed returns true when PA6 reset button is pressed (active low).
func (h *Hardware) ReadResetButtonPressed() bool {
	return getGPIO(GpioResetBtn) == 0
}

// ReadLightADC reads SARADC channel 0 (/dev/jz_adc_aux_0). Higher = brighter.
func (h *Hardware) ReadLightADC() int {
	fd, err := syscall.Open("/dev/jz_adc_aux_0", syscall.O_RDONLY, 0)
	if err != nil {
		return -1
	}
	defer syscall.Close(fd)
	buf := make([]byte, 4)
	n, err := syscall.Read(fd, buf)
	if err != nil || n != 4 {
		return -1
	}
	return int(binary.LittleEndian.Uint32(buf))
}

// SetStatusLED toggles status LEDs (PA9 blue, turns off PA8/PA16/PA17).
func (h *Hardware) SetStatusLED(on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	setGPIO(GpioLed0, false)
	setGPIO(GpioLedWifiA, false)
	setGPIO(GpioLedWifiB, false)
	setGPIO(GpioLedBlue, on)
}

// SetNightMode switches IR-Cut H-bridge (150ms pulse on PB17/PB18) and IR LED (PB25).
func (h *Hardware) SetNightMode(night bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.isNight = night
	if night {
		setGPIO(GpioIrcutP, false)
		setGPIO(GpioIrcutN, true)
		time.Sleep(150 * time.Millisecond)
		setGPIO(GpioIrcutN, false)
		setGPIO(GpioIrLed, true)
	} else {
		setGPIO(GpioIrLed, false)
		setGPIO(GpioIrcutN, false)
		setGPIO(GpioIrcutP, true)
		time.Sleep(150 * time.Millisecond)
		setGPIO(GpioIrcutP, false)
	}
}

func (h *Hardware) IsNight() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.isNight
}

// ListSounds returns available .wav filenames from built-in royalty-free sounds, /mnt/conf/snd, and /mnt/mtd/snd.
func ListSounds() []string {
	seen := make(map[string]struct{})
	for _, s := range BuiltinSoundNames() {
		seen[s] = struct{}{}
	}
	for _, dir := range []string{"/mnt/conf/snd", "/mnt/mtd/snd"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if strings.HasSuffix(strings.ToLower(name), ".wav") {
				seen[name] = struct{}{}
			}
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Strings(out)
	if len(out) == 0 {
		out = []string{"treat_chime.wav"}
	}
	return out
}

// ResolveSoundPath safely resolves a .wav filename in /mnt/conf/snd or /mnt/mtd/snd.
func ResolveSoundPath(name string) string {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == "/" || !strings.HasSuffix(strings.ToLower(base), ".wav") {
		base = "speak_default.wav"
	}
	for _, dir := range []string{"/mnt/conf/snd", "/mnt/mtd/snd"} {
		p := filepath.Join(dir, base)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return "/mnt/mtd/snd/speak_default.wav"
}

const (
	customSoundDir = "/mnt/conf/snd"
	minConfFreeKB  = 96
)

// ConfFreeKB returns free space in KiB on /mnt/conf.
func ConfFreeKB() int {
	return dirFreeKB("/mnt/conf")
}

// MTDFreeKB returns free space in KiB on /mnt/mtd.
func MTDFreeKB() int {
	return dirFreeKB("/mnt/mtd")
}

func dirFreeKB(path string) int {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int((st.Bavail * uint64(st.Bsize)) / 1024)
}

// ListCustomSounds returns user-uploaded/recorded .wav filenames stored in /mnt/conf/snd.
func ListCustomSounds() []string {
	entries, err := os.ReadDir(customSoundDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(strings.ToLower(e.Name()), ".wav") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// SaveCustomSound transcodes an uploaded WAV to compact 8kHz mu-law WAV (8 KB/s, max 10s) and saves it to /mnt/conf/snd.
func SaveCustomSound(name string, rawWAV []byte) (string, error) {
	if len(rawWAV) > 256*1024 {
		return "", errors.New("file too large (max 256 KB)")
	}
	compact, err := TranscodeWAVToCompactULaw(rawWAV)
	if err != nil {
		return "", err
	}
	return writeCompactCustomSound(name, compact)
}

func writeCompactCustomSound(name string, compactWAV []byte) (string, error) {
	clean := SanitizeSoundName(name)
	if err := os.MkdirAll(customSoundDir, 0755); err != nil {
		return "", err
	}
	dst := filepath.Join(customSoundDir, clean)
	// Account for temporary .tmp file existing alongside any previous version before rename
	needKB := (len(compactWAV) / 1024) + 8
	freeKB := ConfFreeKB()
	if freeKB >= 0 && (freeKB-needKB) < minConfFreeKB {
		return "", fmt.Errorf("insufficient space on /mnt/conf (%d KB free, min %d KB reserved) - delete an older sound first", freeKB, minConfFreeKB)
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, compactWAV, 0644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return clean, nil
}

// DeleteCustomSound removes a custom .wav file from /mnt/conf/snd (built-in sounds in /mnt/mtd/snd are protected).
func DeleteCustomSound(name string) error {
	base := filepath.Base(strings.TrimSpace(name))
	if base == "" || base == "." || base == ".." || base == "/" || !strings.HasSuffix(strings.ToLower(base), ".wav") {
		return errors.New("invalid filename")
	}
	p := filepath.Join(customSoundDir, base)
	fi, err := os.Stat(p)
	if err != nil || fi.IsDir() {
		return errors.New("only custom sounds can be deleted")
	}
	return os.Remove(p)
}

// RecordFromCameraMic captures live 8kHz G.711 mu-law audio from local prudynt RTSP (/ch1) and saves it to /mnt/conf/snd.
func RecordFromCameraMic(name string, durationSec int) (string, error) {
	if durationSec < 1 {
		durationSec = 4
	}
	if durationSec > 8 {
		durationSec = 8
	}
	conn, err := net.DialTimeout("tcp", "127.0.0.1:554", 2*time.Second)
	if err != nil {
		return "", fmt.Errorf("local RTSP unavailable: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Duration(durationSec+5) * time.Second))

	br := bufio.NewReader(conn)
	url := "rtsp://127.0.0.1:554/ch1"
	rtspU, rtspP := getRTSPCredentials()
	wwwAuth := ""
	cseq := 1
	sendRaw := func(req string) (string, string, error) {
		if _, err := conn.Write([]byte(req)); err != nil {
			return "", "", err
		}
		var hdr strings.Builder
		cl := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return "", "", err
			}
			hdr.WriteString(line)
			tl := strings.TrimSpace(line)
			if tl == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(tl), "content-length:") {
				cl, _ = strconv.Atoi(strings.TrimSpace(tl[len("content-length:"):]))
			}
		}
		body := ""
		if cl > 0 && cl < 65536 {
			b := make([]byte, cl)
			if _, err := io.ReadFull(br, b); err != nil {
				return hdr.String(), "", err
			}
			body = string(b)
		}
		return hdr.String(), body, nil
	}
	doReq := func(method, reqURI, extraHeaders string) (string, string, error) {
		authHdr := ""
		if wwwAuth != "" {
			if v, ok := BuildRTSPAuthHeader(wwwAuth, method, reqURI, rtspU, rtspP); ok {
				authHdr = "Authorization: " + v + "\r\n"
			}
		}
		req := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\n%s%s\r\n", method, reqURI, cseq, authHdr, extraHeaders)
		cseq++
		h, b, err := sendRaw(req)
		if err != nil {
			return h, b, err
		}
		if strings.Contains(h, "401 ") {
			if ch := extractWWWAuthenticate(h); ch != "" {
				wwwAuth = ch
				if v, ok := BuildRTSPAuthHeader(wwwAuth, method, reqURI, rtspU, rtspP); ok {
					req2 := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\nAuthorization: %s\r\n%s\r\n", method, reqURI, cseq, v, extraHeaders)
					cseq++
					return sendRaw(req2)
				}
			}
		}
		return h, b, nil
	}

	dh, sdp, err := doReq("DESCRIBE", url, "Accept: application/sdp\r\n")
	if err != nil || !strings.Contains(dh, "200 OK") {
		return "", errors.New("RTSP DESCRIBE rejected")
	}

	// Find video track + incoming PCMU audio track (prudynt streams audio when video track is active)
	var videoTrack, audioTrack string
	curMedia := ""
	isSendOnly := false
	curCtrl := ""
	flushTrack := func() {
		if curCtrl == "" || isSendOnly {
			return
		}
		if curMedia == "video" && videoTrack == "" {
			videoTrack = curCtrl
		} else if curMedia == "audio" && audioTrack == "" {
			audioTrack = curCtrl
		}
	}
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "m=") {
			flushTrack()
			if strings.HasPrefix(line, "m=video") {
				curMedia = "video"
			} else if strings.HasPrefix(line, "m=audio") {
				curMedia = "audio"
			} else {
				curMedia = ""
			}
			isSendOnly = false
			curCtrl = ""
		} else {
			if line == "a=sendonly" {
				isSendOnly = true
			} else if strings.HasPrefix(line, "a=control:") {
				curCtrl = strings.TrimPrefix(line, "a=control:")
			}
		}
	}
	flushTrack()
	if audioTrack == "" {
		return "", errors.New("RTSP microphone track not found")
	}
	resolveTrack := func(tr string) string {
		if strings.HasPrefix(tr, "rtsp://") {
			return tr
		}
		return url + "/" + strings.TrimPrefix(tr, "/")
	}

	session := ""
	if videoTrack != "" {
		shv, _, err := doReq("SETUP", resolveTrack(videoTrack), "Transport: RTP/AVP/TCP;unicast;interleaved=2-3\r\n")
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(shv, "\n") {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "session:") {
				session = strings.TrimSpace(strings.SplitN(strings.TrimSpace(line)[8:], ";", 2)[0])
			}
		}
	}

	sessHdr := ""
	if session != "" {
		sessHdr = fmt.Sprintf("Session: %s\r\n", session)
	}
	sh, _, err := doReq("SETUP", resolveTrack(audioTrack), sessHdr+"Transport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n")
	if err != nil {
		return "", err
	}
	if session == "" {
		for _, line := range strings.Split(sh, "\n") {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "session:") {
				session = strings.TrimSpace(strings.SplitN(strings.TrimSpace(line)[8:], ";", 2)[0])
			}
		}
	}
	if session == "" {
		return "", errors.New("missing RTSP session")
	}

	// Send PLAY and stream directly (Live555 may interleave RTCP before PLAY 200 OK)
	playAuth := ""
	if wwwAuth != "" {
		if v, ok := BuildRTSPAuthHeader(wwwAuth, "PLAY", url, rtspU, rtspP); ok {
			playAuth = "Authorization: " + v + "\r\n"
		}
	}
	if _, err := conn.Write([]byte(fmt.Sprintf("PLAY %s RTSP/1.0\r\nCSeq: %d\r\n%sSession: %s\r\nRange: npt=0.000-\r\n\r\n", url, cseq, playAuth, session))); err != nil {
		return "", err
	}
	cseq++

	targetBytes := durationSec * 8000
	ulaw := make([]byte, 0, targetBytes+2048)
	deadline := time.Now().Add(time.Duration(durationSec)*time.Second + 2000*time.Millisecond)
	pktBuf := make([]byte, 65536)

	for len(ulaw) < targetBytes && time.Now().Before(deadline) {
		b, err := br.ReadByte()
		if err != nil {
			break
		}
		if b != '$' {
			continue
		}
		var hdr3 [3]byte
		if _, err := io.ReadFull(br, hdr3[:]); err != nil {
			break
		}
		chanID := hdr3[0]
		plen := int(binary.BigEndian.Uint16(hdr3[1:3]))
		if plen > len(pktBuf) {
			break
		}
		pkt := pktBuf[:plen]
		if _, err := io.ReadFull(br, pkt); err != nil {
			break
		}
		// Channel 0 = audio RTP (PCMU, PT=0)
		if chanID == 0 && len(pkt) > 12 && (pkt[0]&0xc0) == 0x80 && (pkt[1]&0x7f) == 0 {
			hdrLen := 12 + int(pkt[0]&0x0f)*4
			if hdrLen < len(pkt) {
				ulaw = append(ulaw, pkt[hdrLen:]...)
			}
		}
	}

	_, _ = conn.Write([]byte(fmt.Sprintf("TEARDOWN %s RTSP/1.0\r\nCSeq: %d\r\nSession: %s\r\n\r\n", url, cseq, session)))

	if len(ulaw) < 1600 {
		return "", errors.New("no audio data captured from camera microphone")
	}
	if len(ulaw) > targetBytes {
		ulaw = ulaw[:targetBytes]
	}
	return writeCompactCustomSound(name, BuildULawWAV(ulaw))
}

// PlaySound plays a call sound by filename: custom (/mnt/conf/snd), built-in royalty-free synthesis, or factory (/mnt/mtd/snd).
func (h *Hardware) PlaySound(name string) error {
	base := filepath.Base(strings.TrimSpace(name))
	if base != "" && base != "." && base != ".." && base != "/" && strings.HasSuffix(strings.ToLower(base), ".wav") {
		p := filepath.Join(customSoundDir, base)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return h.PlayWAV(p)
		}
		if pcm, ok := SynthesizeBuiltinPCM16(base); ok {
			return h.playPCM16(pcm)
		}
		p = filepath.Join("/mnt/mtd/snd", base)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return h.PlayWAV(p)
		}
	}
	if pcm, ok := SynthesizeBuiltinPCM16("treat_chime.wav"); ok {
		return h.playPCM16(pcm)
	}
	return h.PlayWAV("/mnt/mtd/snd/speak_default.wav")
}

// PlayWAV plays an 8kHz WAV file (PCM16 or compact G.711 mu-law) through /dev/dsp, falling back to local RTSP backchannel if /dev/dsp is busy.
func (h *Hardware) PlayWAV(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	pcm, err := DecodeWAVToPCM16(data)
	if err != nil {
		return err
	}
	return h.playPCM16(pcm)
}

func (h *Hardware) playPCM16(pcm []byte) error {
	h.audioMu.Lock()
	defer h.audioMu.Unlock()

	if err := h.playViaDSP(pcm); err == nil {
		return nil
	}
	// Fallback when prudynt owns /dev/dsp AO for RTSP backchannel
	return playViaRTSPBackchannel(pcm)
}

func (h *Hardware) playViaDSP(pcm []byte) error {
	fd, err := syscall.Open("/dev/dsp", syscall.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)

	fmtVal := int32(afmtS16LE)
	chVal := int32(1)
	rateVal := int32(8000)
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlDspSetfmt, uintptr(unsafe.Pointer(&fmtVal)))
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlDspChan, uintptr(unsafe.Pointer(&chVal)))
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlDspSpeed, uintptr(unsafe.Pointer(&rateVal)))
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlExtEnableAo, 1); errno != 0 {
		return errno
	}

	if h.manualSpkGpio {
		setGPIO(GpioSpeaker, true)
		time.Sleep(50 * time.Millisecond)
	}
	defer func() {
		time.Sleep(120 * time.Millisecond)
		if h.manualSpkGpio {
			setGPIO(GpioSpeaker, false)
		}
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlExtDisableAo, 1)
	}()

	type aoStream struct {
		data uintptr
		size int32
	}
	const chunk = 640
	for off := 0; off < len(pcm); off += chunk {
		end := off + chunk
		if end > len(pcm) {
			end = len(pcm)
		}
		seg := pcm[off:end]
		if len(seg) < chunk {
			padded := make([]byte, chunk)
			copy(padded, seg)
			seg = padded
		}
		st := aoStream{
			data: uintptr(unsafe.Pointer(&seg[0])),
			size: int32(len(seg)),
		}
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), sndctlExtSetAoStream, uintptr(unsafe.Pointer(&st))); errno != 0 {
			runtime.KeepAlive(seg)
			return errno
		}
		runtime.KeepAlive(seg)
	}
	return nil
}

// playViaRTSPBackchannel streams 8kHz S16LE PCM as G.711 PCMU RTP packets to prudynt's local RTSP backchannel.
func playViaRTSPBackchannel(pcm []byte) error {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:554", 2*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))

	br := bufio.NewReader(conn)
	url := "rtsp://127.0.0.1:554/ch0"
	rtspU, rtspP := getRTSPCredentials()
	wwwAuth := ""
	cseq := 1
	sendRaw := func(req string) (string, string, error) {
		if _, err := conn.Write([]byte(req)); err != nil {
			return "", "", err
		}
		var hdr strings.Builder
		cl := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return "", "", err
			}
			hdr.WriteString(line)
			tl := strings.TrimSpace(line)
			if tl == "" {
				break
			}
			if strings.HasPrefix(strings.ToLower(tl), "content-length:") {
				cl, _ = strconv.Atoi(strings.TrimSpace(tl[len("content-length:"):]))
			}
		}
		body := ""
		if cl > 0 && cl < 65536 {
			b := make([]byte, cl)
			for off := 0; off < cl; {
				n, err := br.Read(b[off:])
				if err != nil {
					return hdr.String(), "", err
				}
				off += n
			}
			body = string(b)
		}
		return hdr.String(), body, nil
	}
	doReq := func(method, reqURI, extraHeaders string) (string, string, error) {
		authHdr := ""
		if wwwAuth != "" {
			if v, ok := BuildRTSPAuthHeader(wwwAuth, method, reqURI, rtspU, rtspP); ok {
				authHdr = "Authorization: " + v + "\r\n"
			}
		}
		req := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\n%s%s\r\n", method, reqURI, cseq, authHdr, extraHeaders)
		cseq++
		h, b, err := sendRaw(req)
		if err != nil {
			return h, b, err
		}
		if strings.Contains(h, "401 ") {
			if ch := extractWWWAuthenticate(h); ch != "" {
				wwwAuth = ch
				if v, ok := BuildRTSPAuthHeader(wwwAuth, method, reqURI, rtspU, rtspP); ok {
					req2 := fmt.Sprintf("%s %s RTSP/1.0\r\nCSeq: %d\r\nAuthorization: %s\r\n%s\r\n", method, reqURI, cseq, v, extraHeaders)
					cseq++
					return sendRaw(req2)
				}
			}
		}
		return h, b, nil
	}

	// 1. DESCRIBE with ONVIF backchannel header
	dh, sdp, err := doReq("DESCRIBE", url, "Accept: application/sdp\r\nRequire: www.onvif.org/ver20/backchannel\r\n")
	if err != nil || !strings.Contains(dh, "200 OK") {
		return fmt.Errorf("RTSP backchannel DESCRIBE failed: %v", err)
	}

	// Find sendonly audio track control URL
	var track string
	inAudio := false
	isSendOnly := false
	curCtrl := ""
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "m=") {
			if inAudio && isSendOnly && curCtrl != "" {
				track = curCtrl
				break
			}
			inAudio = strings.HasPrefix(line, "m=audio")
			isSendOnly = false
			curCtrl = ""
		} else if inAudio {
			if line == "a=sendonly" {
				isSendOnly = true
			} else if strings.HasPrefix(line, "a=control:") {
				curCtrl = strings.TrimPrefix(line, "a=control:")
			}
		}
	}
	if track == "" && inAudio && isSendOnly && curCtrl != "" {
		track = curCtrl
	}
	if track == "" {
		return fmt.Errorf("no RTSP backchannel track found")
	}
	if !strings.HasPrefix(track, "rtsp://") {
		track = url + "/" + strings.TrimPrefix(track, "/")
	}

	// 2. SETUP TCP interleaved 0-1
	sh, _, err := doReq("SETUP", track, "Require: www.onvif.org/ver20/backchannel\r\nTransport: RTP/AVP/TCP;unicast;interleaved=0-1\r\n")
	if err != nil {
		return err
	}
	session := ""
	for _, line := range strings.Split(sh, "\n") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "session:") {
			session = strings.TrimSpace(strings.SplitN(strings.TrimSpace(line)[8:], ";", 2)[0])
		}
	}
	if session == "" {
		return fmt.Errorf("no RTSP session for backchannel")
	}

	// 3. PLAY
	_, _, err = doReq("PLAY", url, fmt.Sprintf("Session: %s\r\nRequire: www.onvif.org/ver20/backchannel\r\n", session))
	if err != nil {
		return err
	}

	// 4. Stream PCMU RTP packets (160 samples = 20ms per packet)
	const samplesPerPkt = 160
	var seq uint16 = 1
	var ts uint32 = 0
	const ssrc uint32 = 0x50333031
	pkt := make([]byte, 4+12+samplesPerPkt)
	pkt[0] = '$'
	pkt[1] = 0
	binary.BigEndian.PutUint16(pkt[2:4], 12+samplesPerPkt)
	pkt[4] = 0x80 // V=2
	pkt[5] = 0x00 // PT=0 (PCMU)
	binary.BigEndian.PutUint32(pkt[12:16], ssrc)

	for off := 0; off < len(pcm); off += samplesPerPkt * 2 {
		binary.BigEndian.PutUint16(pkt[6:8], seq)
		binary.BigEndian.PutUint32(pkt[8:12], ts)
		for i := 0; i < samplesPerPkt; i++ {
			pos := off + i*2
			var s int16
			if pos+1 < len(pcm) {
				s = int16(binary.LittleEndian.Uint16(pcm[pos : pos+2]))
			}
			pkt[16+i] = linearToULaw(s)
		}
		if _, err := conn.Write(pkt); err != nil {
			return err
		}
		seq++
		ts += samplesPerPkt
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)

	// 5. TEARDOWN
	_, _, _ = doReq("TEARDOWN", url, fmt.Sprintf("Session: %s\r\n", session))
	return nil
}
