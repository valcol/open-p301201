package mdns

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
)

func TestBuildAnnouncementAndNameDecode(t *testing.T) {
	svc := Service{
		InstanceName: "open-p301201",
		ServiceType:  "_esphomelib._tcp",
		HostName:     "open-p301201",
		Port:         6053,
		TXT:          []string{"version=2025.12.0", "mac=020000000001", "friendly_name=Open-P301201 Pet Camera"},
	}
	pkt := BuildAnnouncement(svc, net.IPv4(192, 0, 2, 10))
	if len(pkt) < 80 {
		t.Fatalf("packet too short: %d", len(pkt))
	}
	flags := binary.BigEndian.Uint16(pkt[2:4])
	if flags != 0x8400 {
		t.Fatalf("expected flags 0x8400, got 0x%x", flags)
	}
	ancount := binary.BigEndian.Uint16(pkt[6:8])
	if ancount != 5 {
		t.Fatalf("expected 5 answers, got %d", ancount)
	}
	if !bytes.Contains(pkt, []byte("mac=020000000001")) {
		t.Fatalf("missing mac TXT record")
	}
	if !bytes.Contains(pkt, []byte{192, 0, 2, 10}) {
		t.Fatalf("missing IPv4 A record")
	}
	name, _, ok := readDNSName(pkt, 12)
	if !ok || name != "_services._dns-sd._udp.local" {
		t.Fatalf("unexpected first RR name: %q ok=%v", name, ok)
	}
}
