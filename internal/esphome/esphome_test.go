package esphome

import (
	"bufio"
	"encoding/binary"
	"net"
	"testing"
)

func sendClientFrame(t *testing.T, c net.Conn, msgType uint64, payload []byte) {
	t.Helper()
	var hdr []byte
	hdr = append(hdr, 0x00)
	hdr = binary.AppendUvarint(hdr, uint64(len(payload)))
	hdr = binary.AppendUvarint(hdr, msgType)
	if _, err := c.Write(hdr); err != nil {
		t.Fatalf("write hdr: %v", err)
	}
	if len(payload) > 0 {
		if _, err := c.Write(payload); err != nil {
			t.Fatalf("write payload: %v", err)
		}
	}
}

func TestHandshakeEntitiesAndCommands(t *testing.T) {
	var threw, ledSet bool
	var nightMode string
	srv := NewServer(DeviceMeta{
		Name:         "open-p301201",
		FriendlyName: "Open-P301201 Pet Camera",
		MAC:          "02:00:00:00:00:01",
		Model:        "P301201",
		Manufacturer: "Open-P301201",
		Version:      "2025.12.0",
		WebPort:      8080,
	}, Callbacks{
		GetState: func() State {
			return State{
				MCUVersion:        "V1.0.6",
				PTZAngle:          135,
				LightADC:          700,
				NightMode:         "auto",
				StatusLED:         true,
				ThrowCount:        2,
				TodayThrows:       3,
				LastThrowResult:   "ok",
				ThrowSoundEnabled: true,
				CallSound:         "speak_default.wav",
				AvailableSounds:   []string{"speak_default.wav", "succ.wav"},
			}
		},
		Throw:         func(n int) { threw = true },
		SetThrowCount: func(n int) {},
		PTZAction:     func(a string, ang float64) {},
		CallPet:       func() {},
		SetNight:      func(m string) { nightMode = m },
		SetLED:        func(on bool) { ledSet = on },
		SetThrowSound: func(en bool) {},
		SetCallSound:  func(s string) {},
	})

	c1, c2 := net.Pipe()
	defer c1.Close()
	go srv.handleClient(c2)

	br := bufio.NewReader(c1)

	// 1. Hello
	sendClientFrame(t, c1, msgHelloRequest, pbString(nil, 1, "test-ha"))
	mt, _, err := readFrame(br)
	if err != nil || mt != msgHelloResponse {
		t.Fatalf("expected HelloResponse(2), got %d err=%v", mt, err)
	}

	// 2. Connect
	sendClientFrame(t, c1, msgConnectRequest, nil)
	mt, _, err = readFrame(br)
	if err != nil || mt != msgConnectResponse {
		t.Fatalf("expected ConnectResponse(4), got %d err=%v", mt, err)
	}

	// 3. DeviceInfo
	sendClientFrame(t, c1, msgDeviceInfoRequest, nil)
	mt, payload, err := readFrame(br)
	if err != nil || mt != msgDeviceInfoResponse || len(payload) < 20 {
		t.Fatalf("expected DeviceInfoResponse(10), got %d len=%d err=%v", mt, len(payload), err)
	}

	// 4. ListEntities
	sendClientFrame(t, c1, msgListEntitiesRequest, nil)
	count := 0
	for {
		mt, _, err = readFrame(br)
		if err != nil {
			t.Fatalf("read entity: %v", err)
		}
		if mt == msgListEntitiesDoneResponse {
			break
		}
		count++
	}
	if count != 27 {
		t.Fatalf("expected 27 entities, got %d", count)
	}

	// 5. SubscribeStates
	sendClientFrame(t, c1, msgSubscribeStatesRequest, nil)
	for i := 0; i < 20; i++ {
		if _, _, err := readFrame(br); err != nil {
			t.Fatalf("state %d: %v", i, err)
		}
	}

	// 6. Commands: Switch + Select + Button + Ping
	var sw []byte
	sw = pbFixed32(sw, 1, keyStatusLED)
	sw = pbVarint(sw, 2, 1)
	sendClientFrame(t, c1, msgSwitchCommandRequest, sw)

	var sel []byte
	sel = pbFixed32(sel, 1, keyNightMode)
	sel = pbString(sel, 2, "night")
	sendClientFrame(t, c1, msgSelectCommandRequest, sel)

	sendClientFrame(t, c1, msgButtonCommandRequest, pbFixed32(nil, 1, keyThrow1))
	sendClientFrame(t, c1, msgPingRequest, nil)
	mt, _, err = readFrame(br)
	if err != nil || mt != msgPingResponse {
		t.Fatalf("expected PingResponse(8), got %d err=%v", mt, err)
	}
	if !ledSet || nightMode != "night" {
		t.Fatalf("commands not dispatched: ledSet=%v nightMode=%q", ledSet, nightMode)
	}
	_ = threw
}
