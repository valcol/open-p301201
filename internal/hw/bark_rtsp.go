//go:build linux

package hw

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// BarkMonitor streams 8 kHz G.711 u-law audio from local prudynt RTSP (/ch1) when enabled
// and invokes onBark whenever BarkAnalyzer confirms a bark event.
type BarkMonitor struct {
	analyzer *BarkAnalyzer
	onBark   func()

	mu      sync.Mutex
	enabled bool
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

func NewBarkMonitor(sensitivity string, onBark func()) *BarkMonitor {
	return &BarkMonitor{
		analyzer: NewBarkAnalyzer(sensitivity),
		onBark:   onBark,
	}
}

func (m *BarkMonitor) SetSensitivity(s string) {
	m.analyzer.SetSensitivity(s)
}

func (m *BarkMonitor) MuteFor(d time.Duration) {
	m.analyzer.MuteFor(d)
}

func (m *BarkMonitor) SetEnabled(en bool) {
	m.mu.Lock()
	if en == m.enabled {
		m.mu.Unlock()
		return
	}
	if en {
		m.enabled = true
		ch := make(chan struct{})
		m.stopCh = ch
		m.wg.Add(1)
		m.mu.Unlock()
		go m.runLoop(ch)
		return
	}
	m.enabled = false
	ch := m.stopCh
	m.stopCh = nil
	m.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	m.wg.Wait()
}

func (m *BarkMonitor) runLoop(stopCh chan struct{}) {
	defer m.wg.Done()
	for {
		select {
		case <-stopCh:
			return
		default:
		}
		_ = m.streamOnce(stopCh)
		select {
		case <-stopCh:
			return
		case <-time.After(3 * time.Second):
		}
	}
}

func (m *BarkMonitor) streamOnce(stopCh chan struct{}) error {
	conn, err := net.DialTimeout("tcp", "127.0.0.1:554", 2*time.Second)
	if err != nil {
		return err
	}
	doneConn := make(chan struct{})
	go func() {
		select {
		case <-stopCh:
			_ = conn.Close()
		case <-doneConn:
		}
	}()
	defer func() {
		close(doneConn)
		_ = conn.Close()
	}()

	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	br := bufio.NewReaderSize(conn, 8192)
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
		return fmt.Errorf("DESCRIBE failed")
	}

	var videoTrack, audioTrack string
	curMedia, curCtrl := "", ""
	isSendOnly := false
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
		} else if line == "a=sendonly" {
			isSendOnly = true
		} else if strings.HasPrefix(line, "a=control:") {
			curCtrl = strings.TrimPrefix(line, "a=control:")
		}
	}
	flushTrack()
	if audioTrack == "" {
		return fmt.Errorf("audio track not found")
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
			return err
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
		return err
	}
	if session == "" {
		for _, line := range strings.Split(sh, "\n") {
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "session:") {
				session = strings.TrimSpace(strings.SplitN(strings.TrimSpace(line)[8:], ";", 2)[0])
			}
		}
	}
	if session == "" {
		return fmt.Errorf("missing RTSP session")
	}

	playAuth := ""
	if wwwAuth != "" {
		if v, ok := BuildRTSPAuthHeader(wwwAuth, "PLAY", url, rtspU, rtspP); ok {
			playAuth = "Authorization: " + v + "\r\n"
		}
	}
	if _, err := conn.Write([]byte(fmt.Sprintf("PLAY %s RTSP/1.0\r\nCSeq: %d\r\n%sSession: %s\r\nRange: npt=0.000-\r\n\r\n", url, cseq, playAuth, session))); err != nil {
		return err
	}

	pktBuf := make([]byte, 65536)
	audioAccum := make([]byte, 0, barkFrameSize*2)
	for {
		select {
		case <-stopCh:
			return nil
		default:
		}
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		b, err := br.ReadByte()
		if err != nil {
			return err
		}
		if b != '$' {
			continue
		}
		var hdr3 [3]byte
		if _, err := io.ReadFull(br, hdr3[:]); err != nil {
			return err
		}
		chanID := hdr3[0]
		plen := int(binary.BigEndian.Uint16(hdr3[1:3]))
		if plen > len(pktBuf) {
			return fmt.Errorf("oversized RTP packet")
		}
		pkt := pktBuf[:plen]
		if _, err := io.ReadFull(br, pkt); err != nil {
			return err
		}
		if chanID == 0 && len(pkt) > 12 && (pkt[0]&0xc0) == 0x80 && (pkt[1]&0x7f) == 0 {
			hdrLen := 12 + int(pkt[0]&0x0f)*4
			if hdrLen < len(pkt) {
				audioAccum = append(audioAccum, pkt[hdrLen:]...)
				for len(audioAccum) >= barkFrameSize {
					if m.analyzer.ProcessULawFrame(audioAccum[:barkFrameSize], time.Now()) && m.onBark != nil {
						go m.onBark()
					}
					audioAccum = audioAccum[barkFrameSize:]
				}
			}
		}
	}
}
