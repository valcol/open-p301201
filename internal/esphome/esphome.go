package esphome

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"time"
)

// ESPHome Native API message type IDs (from api.proto)
const (
	msgHelloRequest                     = 1
	msgHelloResponse                    = 2
	msgConnectRequest                   = 3
	msgConnectResponse                  = 4
	msgDisconnectRequest                = 5
	msgDisconnectResponse               = 6
	msgPingRequest                      = 7
	msgPingResponse                     = 8
	msgDeviceInfoRequest                = 9
	msgDeviceInfoResponse               = 10
	msgListEntitiesRequest              = 11
	msgListEntitiesBinarySensorResponse = 12
	msgListEntitiesSensorResponse       = 16
	msgListEntitiesSwitchResponse       = 17
	msgListEntitiesTextSensorResponse   = 18
	msgListEntitiesDoneResponse         = 19
	msgSubscribeStatesRequest           = 20
	msgBinarySensorStateResponse        = 21
	msgSensorStateResponse              = 25
	msgSwitchStateResponse              = 26
	msgTextSensorStateResponse          = 27
	msgSubscribeLogsRequest             = 28
	msgSwitchCommandRequest             = 33
	msgSubscribeHAServicesRequest       = 34
	msgSubscribeHAStatesRequest         = 38
	msgListEntitiesNumberResponse       = 49
	msgNumberStateResponse              = 50
	msgNumberCommandRequest             = 51
	msgListEntitiesSelectResponse       = 52
	msgSelectStateResponse              = 53
	msgSelectCommandRequest             = 54
	msgListEntitiesButtonResponse       = 61
	msgButtonCommandRequest             = 62
)

// State represents the live device state pushed to Home Assistant clients.
type State struct {
	MCUVersion        string
	FoodCoverOpen     bool
	LensCoverClosed   bool
	PTZAngle          float64
	LightADC          int
	NightMode         string
	StatusLED         bool
	ThrowCount        int
	TodayThrows       int
	LastThrowResult   string
	ThrowSoundEnabled   bool
	CallSound           string
	AvailableSounds     []string
	BarkDetected        bool
	TodayBarks          int
	BarkEnabled         bool
	BarkSensitivity     string
	RandomPanEnabled   bool
	RandomPanMaxOffset int
	RandomPanReturn    bool
	ThrowDelayMinSec   int
	ThrowDelayMaxSec   int
}

type Callbacks struct {
	GetState           func() State
	Throw              func(count int)
	SetThrowCount      func(count int)
	PTZAction          func(action string, angle float64)
	CallPet            func()
	SetNight           func(mode string)
	SetLED             func(on bool)
	SetThrowSound      func(enabled bool)
	SetCallSound       func(name string)
	SetBarkEnabled     func(enabled bool)
	SetBarkSensitivity func(sens string)
	SetRandomPan       func(enabled bool)
	SetRandomPanOffset func(deg int)
	SetRandomPanReturn func(ret bool)
	SetThrowDelayMin   func(sec int)
	SetThrowDelayMax   func(sec int)
}

type DeviceMeta struct {
	Name           string // e.g. "open-p301201"
	FriendlyName   string // e.g. "Open-P301201 Pet Camera"
	MAC            string // e.g. "02:00:00:00:00:01"
	Model          string // e.g. "P301201"
	Manufacturer   string // e.g. "Open-P301201"
	Version        string // e.g. "2025.12.0"
	ProjectVersion string // e.g. "v1.0.0"
	WebPort        uint32 // e.g. 8080
}

type clientConn struct {
	conn       net.Conn
	wmu        sync.Mutex
	subscribed bool
	recvC      *noiseCipher
	sendC      *noiseCipher
}

type Server struct {
	meta DeviceMeta
	cb   Callbacks

	mu       sync.Mutex
	clients  map[*clientConn]struct{}
	ln       net.Listener
	noisePSK []byte
}

// Deterministic FNV-1a 32-bit key (ESPHome standard)
func fnv1a(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

// Stable entity keys
var (
	keyThrow1      = fnv1a("throw_1")
	keyThrowCustom = fnv1a("throw_custom")
	keyPTZLeft     = fnv1a("ptz_left")
	keyPTZRight    = fnv1a("ptz_right")
	keyPTZStop     = fnv1a("ptz_stop")
	keyPTZCenter   = fnv1a("ptz_center")
	keyCallPet     = fnv1a("call_pet")
	keyPTZAngle    = fnv1a("ptz_angle")
	keyThrowCount  = fnv1a("throw_count")
	keyStatusLED   = fnv1a("status_led")
	keyThrowSound  = fnv1a("throw_sound_enabled")
	keyNightMode   = fnv1a("night_mode")
	keyCallSound   = fnv1a("call_sound")
	keyFoodCover   = fnv1a("food_cover")
	keyLensCover   = fnv1a("lens_cover")
	keyLightADC    = fnv1a("light_adc")
	keyTodayThrows        = fnv1a("today_throws")
	keyLastThrow          = fnv1a("last_throw")
	keyBarkDetected       = fnv1a("bark_detected")
	keyTodayBarks         = fnv1a("today_barks")
	keyBarkDetection      = fnv1a("bark_detection")
	keyBarkSensitivity    = fnv1a("bark_sensitivity")
	keyRandomPanEnabled   = fnv1a("random_pan_enabled")
	keyRandomPanMaxOffset = fnv1a("random_pan_max_offset")
	keyRandomPanReturn    = fnv1a("random_pan_return")
	keyThrowDelayMin      = fnv1a("throw_delay_min")
	keyThrowDelayMax      = fnv1a("throw_delay_max")
)

func NewServer(meta DeviceMeta, cb Callbacks) *Server {
	if meta.Name == "" {
		meta.Name = "open-p301201"
	}
	if meta.FriendlyName == "" {
		meta.FriendlyName = "Open-P301201 Pet Camera"
	}
	if meta.Version == "" {
		meta.Version = "2025.12.0"
	}
	if meta.WebPort == 0 {
		meta.WebPort = 8080
	}
	return &Server{
		meta:    meta,
		cb:      cb,
		clients: make(map[*clientConn]struct{}),
	}
}

func (s *Server) Start(addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.ln = ln
	log.Printf("ESPHome Native API listening on %s", addr)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleClient(conn)
		}
	}()
	return nil
}

// SetNoisePSK configures (32-byte key) or disables (nil/empty) Noise_NNpsk0 encryption and disconnects existing clients.
func (s *Server) SetNoisePSK(psk []byte) {
	s.mu.Lock()
	if len(psk) == 32 {
		cp := make([]byte, 32)
		copy(cp, psk)
		s.noisePSK = cp
	} else {
		s.noisePSK = nil
	}
	toClose := make([]net.Conn, 0, len(s.clients))
	for c := range s.clients {
		toClose = append(toClose, c.conn)
	}
	s.mu.Unlock()
	for _, conn := range toClose {
		_ = conn.Close()
	}
}

// NoiseEnabled reports whether a 32-byte Noise PSK is active.
func (s *Server) NoiseEnabled() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.noisePSK) == 32
}

func (s *Server) getNoisePSK() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.noisePSK) != 32 {
		return nil
	}
	cp := make([]byte, 32)
	copy(cp, s.noisePSK)
	return cp
}

func (s *Server) ClientCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

func (s *Server) BroadcastState() {
	st := s.cb.GetState()
	s.mu.Lock()
	list := make([]*clientConn, 0, len(s.clients))
	for c := range s.clients {
		if c.subscribed {
			list = append(list, c)
		}
	}
	s.mu.Unlock()
	for _, c := range list {
		cc := c
		go func() {
			if !s.sendAllStates(cc, st) {
				_ = cc.conn.Close()
			}
		}()
	}
}

func (s *Server) handleClient(conn net.Conn) {
	cc := &clientConn{conn: conn}
	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))

	psk := s.getNoisePSK()
	firstByte, err := br.ReadByte()
	if err != nil {
		_ = conn.Close()
		return
	}
	if len(psk) == 32 {
		// Reject plaintext connections immediately when Noise encryption is enabled
		if firstByte != noiseProtoByte {
			_ = conn.Close()
			return
		}
		macCompact := strings.ToLower(strings.ReplaceAll(s.meta.MAC, ":", ""))
		recvC, sendC, err := serverNoiseHandshake(br, conn, psk, s.meta.Name, macCompact)
		if err != nil {
			_ = conn.Close()
			return
		}
		cc.recvC = recvC
		cc.sendC = sendC
	} else {
		if firstByte != 0x00 {
			_ = conn.Close()
			return
		}
		_ = br.UnreadByte()
	}

	s.mu.Lock()
	s.clients[cc] = struct{}{}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.clients, cc)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	for {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		var (
			msgType uint64
			payload []byte
		)
		if cc.recvC != nil {
			msgType, payload, err = cc.readEncryptedFrame(br)
		} else {
			msgType, payload, err = readFrame(br)
		}
		if err != nil {
			return
		}
		if !s.dispatch(cc, msgType, payload) {
			return
		}
	}
}

func (s *Server) dispatch(cc *clientConn, msgType uint64, payload []byte) bool {
	switch msgType {
	case msgHelloRequest:
		var out []byte
		out = pbVarint(out, 1, 1)  // api_version_major
		out = pbVarint(out, 2, 10) // api_version_minor
		out = pbString(out, 3, "open-p301201 local ("+s.meta.Version+")")
		out = pbString(out, 4, s.meta.Name)
		_ = cc.writeFrame(msgHelloResponse, out)

	case msgConnectRequest:
		// Plaintext no-password accept (invalid_password = false)
		_ = cc.writeFrame(msgConnectResponse, nil)

	case msgDisconnectRequest:
		_ = cc.writeFrame(msgDisconnectResponse, nil)
		return false

	case msgPingRequest:
		_ = cc.writeFrame(msgPingResponse, nil)

	case msgDeviceInfoRequest:
		st := s.cb.GetState()
		var out []byte
		out = pbString(out, 2, s.meta.Name)
		out = pbString(out, 3, s.meta.MAC)
		out = pbString(out, 4, s.meta.Version)
		out = pbString(out, 6, s.meta.Model)
		out = pbString(out, 8, "open-p301201.firmware")
		ver := s.meta.ProjectVersion
		if ver == "" {
			ver = "dev"
		}
		if st.MCUVersion != "" {
			ver = ver + " / MCU " + st.MCUVersion
		}
		out = pbString(out, 9, ver)
		out = pbVarint(out, 10, uint64(s.meta.WebPort))
		out = pbString(out, 12, s.meta.Manufacturer)
		out = pbString(out, 13, s.meta.FriendlyName)
		_ = cc.writeFrame(msgDeviceInfoResponse, out)

	case msgListEntitiesRequest:
		s.sendEntities(cc)

	case msgSubscribeStatesRequest:
		s.mu.Lock()
		cc.subscribed = true
		s.mu.Unlock()
		s.sendAllStates(cc, s.cb.GetState())

	case msgButtonCommandRequest:
		key := decodeKeyOnly(payload)
		switch key {
		case keyThrow1:
			go s.cb.Throw(1)
		case keyThrowCustom:
			st := s.cb.GetState()
			n := st.ThrowCount
			if n < 1 {
				n = 1
			}
			go s.cb.Throw(n)
		case keyPTZLeft:
			go s.cb.PTZAction("left", 0)
		case keyPTZRight:
			go s.cb.PTZAction("right", 0)
		case keyPTZStop:
			go s.cb.PTZAction("stop", 0)
		case keyPTZCenter:
			go s.cb.PTZAction("angle", 135)
		case keyCallPet:
			go s.cb.CallPet()
		}

	case msgSwitchCommandRequest:
		key, val := decodeSwitchCmd(payload)
		switch key {
		case keyStatusLED:
			if s.cb.SetLED != nil {
				s.cb.SetLED(val)
			}
		case keyThrowSound:
			if s.cb.SetThrowSound != nil {
				s.cb.SetThrowSound(val)
			}
		case keyBarkDetection:
			if s.cb.SetBarkEnabled != nil {
				s.cb.SetBarkEnabled(val)
			}
		case keyRandomPanEnabled:
			if s.cb.SetRandomPan != nil {
				s.cb.SetRandomPan(val)
			}
		case keyRandomPanReturn:
			if s.cb.SetRandomPanReturn != nil {
				s.cb.SetRandomPanReturn(val)
			}
		}

	case msgNumberCommandRequest:
		key, val := decodeNumberCmd(payload)
		switch key {
		case keyPTZAngle:
			if s.cb.PTZAction != nil {
				go s.cb.PTZAction("angle", float64(val))
			}
		case keyThrowCount:
			n := int(math.Round(float64(val)))
			if n < 1 {
				n = 1
			}
			if n > 5 {
				n = 5
			}
			if s.cb.SetThrowCount != nil {
				s.cb.SetThrowCount(n)
			}
		case keyRandomPanMaxOffset:
			deg := int(math.Round(float64(val)))
			if deg < 15 {
				deg = 15
			}
			if deg > 135 {
				deg = 135
			}
			if s.cb.SetRandomPanOffset != nil {
				s.cb.SetRandomPanOffset(deg)
			}
		case keyThrowDelayMin:
			sec := int(math.Round(float64(val)))
			if sec < 0 {
				sec = 0
			}
			if sec > 30 {
				sec = 30
			}
			if s.cb.SetThrowDelayMin != nil {
				s.cb.SetThrowDelayMin(sec)
			}
		case keyThrowDelayMax:
			sec := int(math.Round(float64(val)))
			if sec < 0 {
				sec = 0
			}
			if sec > 30 {
				sec = 30
			}
			if s.cb.SetThrowDelayMax != nil {
				s.cb.SetThrowDelayMax(sec)
			}
		}

	case msgSelectCommandRequest:
		key, val := decodeSelectCmd(payload)
		switch key {
		case keyNightMode:
			if s.cb.SetNight != nil {
				s.cb.SetNight(val)
			}
		case keyCallSound:
			if s.cb.SetCallSound != nil {
				s.cb.SetCallSound(val)
			}
		case keyBarkSensitivity:
			if s.cb.SetBarkSensitivity != nil {
				s.cb.SetBarkSensitivity(val)
			}
		}

	case msgSubscribeLogsRequest, msgSubscribeHAServicesRequest, msgSubscribeHAStatesRequest:
		// Silently accepted (no logs/services pushed)
	default:
		// Ignore unknown optional requests without disconnecting
	}
	return true
}

func (s *Server) sendEntities(cc *clientConn) {
	st := s.cb.GetState()

	sendBtn := func(id string, key uint32, name, icon string) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		_ = cc.writeFrame(msgListEntitiesButtonResponse, b)
	}
	sendNum := func(id string, key uint32, name, icon string, minV, maxV, step float32, unit string, mode uint64) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		b = pbFloat32(b, 6, minV)
		b = pbFloat32(b, 7, maxV)
		b = pbFloat32(b, 8, step)
		if unit != "" {
			b = pbString(b, 11, unit)
		}
		b = pbVarint(b, 12, mode) // 1=BOX, 2=SLIDER
		_ = cc.writeFrame(msgListEntitiesNumberResponse, b)
	}
	sendSwitch := func(id string, key uint32, name, icon string) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		_ = cc.writeFrame(msgListEntitiesSwitchResponse, b)
	}
	sendSelect := func(id string, key uint32, name, icon string, opts []string) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		for _, o := range opts {
			b = pbString(b, 6, o)
		}
		_ = cc.writeFrame(msgListEntitiesSelectResponse, b)
	}
	sendBin := func(id string, key uint32, name, devClass string) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, devClass)
		_ = cc.writeFrame(msgListEntitiesBinarySensorResponse, b)
	}
	sendSensor := func(id string, key uint32, name, icon, unit string, decimals int32, stateClass uint64) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		if unit != "" {
			b = pbString(b, 6, unit)
		}
		if decimals != 0 {
			b = pbVarint(b, 7, uint64(decimals))
		}
		if stateClass != 0 {
			b = pbVarint(b, 10, stateClass)
		}
		_ = cc.writeFrame(msgListEntitiesSensorResponse, b)
	}
	sendText := func(id string, key uint32, name, icon string) {
		var b []byte
		b = pbString(b, 1, id)
		b = pbFixed32(b, 2, key)
		b = pbString(b, 3, name)
		b = pbString(b, 5, icon)
		_ = cc.writeFrame(msgListEntitiesTextSensorResponse, b)
	}

	// Buttons
	sendBtn("throw_1", keyThrow1, "Throw 1 Treat", "mdi:paw")
	sendBtn("throw_custom", keyThrowCustom, "Throw Treats", "mdi:food-drumstick")
	sendBtn("ptz_left", keyPTZLeft, "PTZ Left", "mdi:arrow-left-bold")
	sendBtn("ptz_right", keyPTZRight, "PTZ Right", "mdi:arrow-right-bold")
	sendBtn("ptz_stop", keyPTZStop, "PTZ Stop", "mdi:stop")
	sendBtn("ptz_center", keyPTZCenter, "PTZ Center (135°)", "mdi:crosshairs-gps")
	sendBtn("call_pet", keyCallPet, "Play Call Sound", "mdi:volume-high")

	// Numbers
	sendNum("ptz_angle", keyPTZAngle, "PTZ Angle", "mdi:pan-horizontal", 0, 270, 1, "°", 2)
	sendNum("throw_count", keyThrowCount, "Treat Count", "mdi:counter", 1, 5, 1, "", 1)
	sendNum("random_pan_max_offset", keyRandomPanMaxOffset, "Random Pan Max Offset", "mdi:angle-acute", 15, 135, 5, "°", 2)
	sendNum("throw_delay_min", keyThrowDelayMin, "Multi-Throw Min Delay", "mdi:timer-outline", 0, 30, 1, "s", 1)
	sendNum("throw_delay_max", keyThrowDelayMax, "Multi-Throw Max Delay", "mdi:timer-sand", 0, 30, 1, "s", 1)

	// Switches
	sendSwitch("status_led", keyStatusLED, "Status LED", "mdi:led-on")
	sendSwitch("throw_sound_enabled", keyThrowSound, "Pre-Throw Sound", "mdi:bell-ring")
	sendSwitch("bark_detection", keyBarkDetection, "Bark Detection", "mdi:microphone-message")
	sendSwitch("random_pan_enabled", keyRandomPanEnabled, "Random Pan on Multi-Throw", "mdi:shuffle-variant")
	sendSwitch("random_pan_return", keyRandomPanReturn, "Return to Initial Angle", "mdi:restore")

	// Selects
	sendSelect("night_mode", keyNightMode, "Night Vision", "mdi:weather-night", []string{"auto", "day", "night"})
	sounds := st.AvailableSounds
	if len(sounds) == 0 {
		sounds = []string{"treat_chime.wav"}
	}
	sendSelect("call_sound", keyCallSound, "Call Sound", "mdi:music-note", sounds)
	sendSelect("bark_sensitivity", keyBarkSensitivity, "Bark Sensitivity", "mdi:tune", []string{"low", "medium", "high"})

	// Binary sensors
	sendBin("food_cover", keyFoodCover, "Food Lid", "opening")
	sendBin("lens_cover", keyLensCover, "Lens Cover Closed", "safety")
	sendBin("bark_detected", keyBarkDetected, "Bark Detected", "sound")

	// Sensors
	sendSensor("light_adc", keyLightADC, "Ambient Light (ADC)", "mdi:brightness-6", "", 0, 1)
	sendSensor("today_throws", keyTodayThrows, "Treats Today", "mdi:bowl-mix", "", 0, 2)
	sendSensor("today_barks", keyTodayBarks, "Barks Today", "mdi:dog", "", 0, 2)

	// Text sensor
	sendText("last_throw", keyLastThrow, "Last Throw", "mdi:check-circle-outline")

	_ = cc.writeFrame(msgListEntitiesDoneResponse, nil)
}

func (s *Server) sendAllStates(cc *clientConn, st State) bool {
	ok := true
	send := func(mt uint64, b []byte) {
		if !ok {
			return
		}
		if err := cc.writeFrame(mt, b); err != nil {
			ok = false
		}
	}
	sendBin := func(key uint32, v bool) {
		var b []byte
		b = pbFixed32(b, 1, key)
		if v {
			b = pbVarint(b, 2, 1)
		}
		send(msgBinarySensorStateResponse, b)
	}
	sendSens := func(key uint32, v float32) {
		var b []byte
		b = pbFixed32(b, 1, key)
		b = pbFloat32(b, 2, v)
		send(msgSensorStateResponse, b)
	}
	sendSw := func(key uint32, v bool) {
		var b []byte
		b = pbFixed32(b, 1, key)
		if v {
			b = pbVarint(b, 2, 1)
		}
		send(msgSwitchStateResponse, b)
	}
	sendTxt := func(key uint32, v string) {
		var b []byte
		b = pbFixed32(b, 1, key)
		b = pbString(b, 2, v)
		send(msgTextSensorStateResponse, b)
	}
	sendNum := func(key uint32, v float32) {
		var b []byte
		b = pbFixed32(b, 1, key)
		b = pbFloat32(b, 2, v)
		send(msgNumberStateResponse, b)
	}
	sendSel := func(key uint32, v string) {
		var b []byte
		b = pbFixed32(b, 1, key)
		b = pbString(b, 2, v)
		send(msgSelectStateResponse, b)
	}

	sendBin(keyFoodCover, st.FoodCoverOpen)
	sendBin(keyLensCover, st.LensCoverClosed)
	sendBin(keyBarkDetected, st.BarkDetected)
	sendSens(keyLightADC, float32(st.LightADC))
	sendSens(keyTodayThrows, float32(st.TodayThrows))
	sendSens(keyTodayBarks, float32(st.TodayBarks))
	sendSw(keyStatusLED, st.StatusLED)
	sendSw(keyThrowSound, st.ThrowSoundEnabled)
	sendSw(keyBarkDetection, st.BarkEnabled)
	sendSw(keyRandomPanEnabled, st.RandomPanEnabled)
	sendSw(keyRandomPanReturn, st.RandomPanReturn)
	sendTxt(keyLastThrow, st.LastThrowResult)
	sendNum(keyPTZAngle, float32(math.Round(st.PTZAngle)))
	sendNum(keyThrowCount, float32(st.ThrowCount))
	offset := st.RandomPanMaxOffset
	if offset < 15 {
		offset = 45
	}
	sendNum(keyRandomPanMaxOffset, float32(offset))
	sendNum(keyThrowDelayMin, float32(st.ThrowDelayMinSec))
	sendNum(keyThrowDelayMax, float32(st.ThrowDelayMaxSec))
	sendSel(keyNightMode, st.NightMode)
	sendSel(keyCallSound, st.CallSound)
	sens := st.BarkSensitivity
	if sens == "" {
		sens = "medium"
	}
	sendSel(keyBarkSensitivity, sens)
	return ok
}

func (cc *clientConn) writeFrame(msgType uint64, payload []byte) error {
	cc.wmu.Lock()
	defer cc.wmu.Unlock()
	_ = cc.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))

	if cc.sendC != nil {
		if len(payload) > 65500 {
			return fmt.Errorf("encrypted frame too large: %d", len(payload))
		}
		pt := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint16(pt[0:2], uint16(msgType))
		binary.BigEndian.PutUint16(pt[2:4], uint16(len(payload)))
		copy(pt[4:], payload)
		ct, err := cc.sendC.encryptWithAD(nil, pt)
		if err != nil {
			return err
		}
		return writeNoiseFrame(cc.conn, ct)
	}

	var hdr []byte
	hdr = append(hdr, 0x00) // plaintext preamble
	hdr = binary.AppendUvarint(hdr, uint64(len(payload)))
	hdr = binary.AppendUvarint(hdr, msgType)

	if _, err := cc.conn.Write(hdr); err != nil {
		return err
	}
	if len(payload) > 0 {
		if _, err := cc.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (cc *clientConn) readEncryptedFrame(br *bufio.Reader) (uint64, []byte, error) {
	ct, err := readNoiseFrame(br)
	if err != nil {
		return 0, nil, err
	}
	pt, err := cc.recvC.decryptWithAD(nil, ct)
	if err != nil {
		return 0, nil, err
	}
	if len(pt) < 4 {
		return 0, nil, fmt.Errorf("decrypted frame too short: %d", len(pt))
	}
	mt := uint64(binary.BigEndian.Uint16(pt[0:2]))
	pl := int(binary.BigEndian.Uint16(pt[2:4]))
	if 4+pl > len(pt) {
		return 0, nil, fmt.Errorf("invalid decrypted payload length: %d", pl)
	}
	return mt, pt[4 : 4+pl], nil
}

func readFrame(br *bufio.Reader) (uint64, []byte, error) {
	preamble, err := br.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	if preamble != 0x00 {
		return 0, nil, fmt.Errorf("unsupported preamble 0x%02x (only plaintext supported)", preamble)
	}
	length, err := binary.ReadUvarint(br)
	if err != nil {
		return 0, nil, err
	}
	msgType, err := binary.ReadUvarint(br)
	if err != nil {
		return 0, nil, err
	}
	if length > 65536 {
		return 0, nil, fmt.Errorf("frame too large: %d", length)
	}
	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(br, payload); err != nil {
			return 0, nil, err
		}
	}
	return msgType, payload, nil
}

// --- Minimal zero-dep protobuf helpers ---

func pbVarint(dst []byte, field uint64, val uint64) []byte {
	dst = binary.AppendUvarint(dst, (field<<3)|0)
	return binary.AppendUvarint(dst, val)
}

func pbFixed32(dst []byte, field uint64, val uint32) []byte {
	dst = binary.AppendUvarint(dst, (field<<3)|5)
	return binary.LittleEndian.AppendUint32(dst, val)
}

func pbFloat32(dst []byte, field uint64, val float32) []byte {
	return pbFixed32(dst, field, math.Float32bits(val))
}

func pbString(dst []byte, field uint64, val string) []byte {
	if val == "" {
		return dst
	}
	dst = binary.AppendUvarint(dst, (field<<3)|2)
	dst = binary.AppendUvarint(dst, uint64(len(val)))
	return append(dst, val...)
}

func iterFields(b []byte, fn func(field uint64, wire uint64, raw []byte, uvar uint64)) {
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return
		}
		b = b[n:]
		field := tag >> 3
		wire := tag & 0x7
		switch wire {
		case 0:
			v, m := binary.Uvarint(b)
			if m <= 0 {
				return
			}
			b = b[m:]
			fn(field, wire, nil, v)
		case 1:
			if len(b) < 8 {
				return
			}
			fn(field, wire, b[:8], 0)
			b = b[8:]
		case 2:
			l, m := binary.Uvarint(b)
			if m <= 0 || uint64(len(b[m:])) < l {
				return
			}
			b = b[m:]
			fn(field, wire, b[:l], 0)
			b = b[l:]
		case 5:
			if len(b) < 4 {
				return
			}
			fn(field, wire, b[:4], 0)
			b = b[4:]
		default:
			return
		}
	}
}

func decodeKeyOnly(b []byte) uint32 {
	var key uint32
	iterFields(b, func(f, w uint64, raw []byte, _ uint64) {
		if f == 1 && w == 5 && len(raw) == 4 {
			key = binary.LittleEndian.Uint32(raw)
		}
	})
	return key
}

func decodeSwitchCmd(b []byte) (uint32, bool) {
	var key uint32
	var state bool
	iterFields(b, func(f, w uint64, raw []byte, u uint64) {
		if f == 1 && w == 5 && len(raw) == 4 {
			key = binary.LittleEndian.Uint32(raw)
		} else if f == 2 && w == 0 {
			state = u != 0
		}
	})
	return key, state
}

func decodeNumberCmd(b []byte) (uint32, float32) {
	var key uint32
	var val float32
	iterFields(b, func(f, w uint64, raw []byte, _ uint64) {
		if f == 1 && w == 5 && len(raw) == 4 {
			key = binary.LittleEndian.Uint32(raw)
		} else if f == 2 && w == 5 && len(raw) == 4 {
			val = math.Float32frombits(binary.LittleEndian.Uint32(raw))
		}
	})
	return key, val
}

func decodeSelectCmd(b []byte) (uint32, string) {
	var key uint32
	var val string
	iterFields(b, func(f, w uint64, raw []byte, _ uint64) {
		if f == 1 && w == 5 && len(raw) == 4 {
			key = binary.LittleEndian.Uint32(raw)
		} else if f == 2 && w == 2 {
			val = string(raw)
		}
	})
	return key, val
}
