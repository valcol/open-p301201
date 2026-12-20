package mdns

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	mdnsPort = 5353
	ttlSec   = 120
)

var mdnsAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: mdnsPort}

type Service struct {
	InstanceName string // e.g. "open-p301201"
	ServiceType  string // e.g. "_esphomelib._tcp"
	HostName     string // e.g. "open-p301201"
	Port         uint16 // e.g. 6053
	TXT          []string
	GetTXT       func() []string
	GetIP        func() net.IP
}

type Responder struct {
	svc    Service
	conn   *net.UDPConn
	stopCh chan struct{}
	mu     sync.Mutex
}

func Start(svc Service) (*Responder, error) {
	if svc.ServiceType == "" {
		svc.ServiceType = "_esphomelib._tcp"
	}
	if svc.InstanceName == "" {
		svc.InstanceName = "open-p301201"
	}
	if svc.HostName == "" {
		svc.HostName = svc.InstanceName
	}

	var iface *net.Interface
	if ifc, err := net.InterfaceByName("wlan0"); err == nil {
		iface = ifc
	} else if ifc, err := net.InterfaceByName("eth0"); err == nil {
		iface = ifc
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, mdnsAddr)
	if err != nil {
		// Fallback without interface binding
		conn, err = net.ListenMulticastUDP("udp4", nil, mdnsAddr)
		if err != nil {
			return nil, fmt.Errorf("mdns listen: %w", err)
		}
	}
	_ = conn.SetReadBuffer(65536)

	r := &Responder{
		svc:    svc,
		conn:   conn,
		stopCh: make(chan struct{}),
	}
	go r.readLoop()
	go r.announceLoop()
	return r, nil
}

func (r *Responder) Stop() {
	close(r.stopCh)
	_ = r.conn.Close()
}

func (r *Responder) Announce() {
	ip := r.svc.GetIP()
	if ip == nil {
		return
	}
	pkt := BuildAnnouncement(r.svc, ip)
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = r.conn.WriteToUDP(pkt, mdnsAddr)
}

func (r *Responder) announceLoop() {
	// Initial burst so Home Assistant discovers immediately on boot
	for _, d := range []time.Duration{0, 2 * time.Second, 5 * time.Second} {
		if d > 0 {
			select {
			case <-time.After(d):
			case <-r.stopCh:
				return
			}
		}
		r.Announce()
	}
	tk := time.NewTicker(60 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-tk.C:
			r.Announce()
		case <-r.stopCh:
			return
		}
	}
}

func (r *Responder) readLoop() {
	buf := make([]byte, 4096)
	var lastResp time.Time
	svcFull := strings.ToLower(r.svc.ServiceType + ".local")
	instFull := strings.ToLower(r.svc.InstanceName + "." + r.svc.ServiceType + ".local")
	hostFull := strings.ToLower(r.svc.HostName + ".local")
	enumFull := "_services._dns-sd._udp.local"

	for {
		n, _, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-r.stopCh:
				return
			default:
				time.Sleep(100 * time.Millisecond)
				continue
			}
		}
		if n < 12 {
			continue
		}
		flags := binary.BigEndian.Uint16(buf[2:4])
		if flags&0x8000 != 0 {
			// Ignore responses
			continue
		}
		qdCount := int(binary.BigEndian.Uint16(buf[4:6]))
		off := 12
		matched := false
		for i := 0; i < qdCount && off < n; i++ {
			name, nextOff, ok := readDNSName(buf[:n], off)
			if !ok || nextOff+4 > n {
				break
			}
			off = nextOff + 4 // skip QTYPE + QCLASS
			ln := strings.ToLower(strings.TrimSuffix(name, "."))
			if ln == svcFull || ln == instFull || ln == hostFull || ln == enumFull {
				matched = true
				break
			}
		}
		if matched && time.Since(lastResp) >= 400*time.Millisecond {
			lastResp = time.Now()
			r.Announce()
		}
	}
}

func readDNSName(pkt []byte, off int) (string, int, bool) {
	var labels []string
	origNext := -1
	jumped := false
	for steps := 0; steps < 64 && off < len(pkt); steps++ {
		l := int(pkt[off])
		if l == 0 {
			if !jumped {
				origNext = off + 1
			}
			return strings.Join(labels, "."), origNext, true
		}
		if l&0xc0 == 0xc0 {
			if off+1 >= len(pkt) {
				return "", 0, false
			}
			ptr := int(binary.BigEndian.Uint16(pkt[off:off+2]) & 0x3fff)
			if !jumped {
				origNext = off + 2
				jumped = true
			}
			off = ptr
			continue
		}
		if off+1+l > len(pkt) {
			return "", 0, false
		}
		labels = append(labels, string(pkt[off+1:off+1+l]))
		off += 1 + l
	}
	return "", 0, false
}

func encodeDNSName(name string) []byte {
	name = strings.TrimSuffix(name, ".")
	var out []byte
	for _, lbl := range strings.Split(name, ".") {
		if len(lbl) == 0 || len(lbl) > 63 {
			continue
		}
		out = append(out, byte(len(lbl)))
		out = append(out, lbl...)
	}
	out = append(out, 0)
	return out
}

func appendRR(dst []byte, name string, rtype, rclass uint16, ttl uint32, rdata []byte) []byte {
	dst = append(dst, encodeDNSName(name)...)
	dst = binary.BigEndian.AppendUint16(dst, rtype)
	dst = binary.BigEndian.AppendUint16(dst, rclass)
	dst = binary.BigEndian.AppendUint32(dst, ttl)
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(rdata)))
	dst = append(dst, rdata...)
	return dst
}

// BuildAnnouncement builds an RFC 6762/6763 unsolicited mDNS response packet advertising the service.
func BuildAnnouncement(svc Service, ip net.IP) []byte {
	ip4 := ip.To4()
	if ip4 == nil {
		return nil
	}
	svcFQDN := svc.ServiceType + ".local."
	instFQDN := svc.InstanceName + "." + svc.ServiceType + ".local."
	hostFQDN := svc.HostName + ".local."
	enumFQDN := "_services._dns-sd._udp.local."

	// Header: ID=0, Flags=0x8400 (Response + Authoritative), QD=0, AN=5, NS=0, AR=0
	pkt := make([]byte, 12, 512)
	binary.BigEndian.PutUint16(pkt[2:4], 0x8400)
	binary.BigEndian.PutUint16(pkt[6:8], 5)

	// 1. PTR _services._dns-sd._udp.local. -> _esphomelib._tcp.local.
	pkt = appendRR(pkt, enumFQDN, 12, 0x0001, ttlSec, encodeDNSName(svcFQDN))

	// 2. PTR _esphomelib._tcp.local. -> open-p301201._esphomelib._tcp.local.
	pkt = appendRR(pkt, svcFQDN, 12, 0x0001, ttlSec, encodeDNSName(instFQDN))

	// 3. SRV open-p301201._esphomelib._tcp.local. -> 0 0 6053 open-p301201.local. (cache-flush)
	var srvData []byte
	srvData = binary.BigEndian.AppendUint16(srvData, 0)        // priority
	srvData = binary.BigEndian.AppendUint16(srvData, 0)        // weight
	srvData = binary.BigEndian.AppendUint16(srvData, svc.Port) // port
	srvData = append(srvData, encodeDNSName(hostFQDN)...)
	pkt = appendRR(pkt, instFQDN, 33, 0x8001, ttlSec, srvData)

	// 4. TXT open-p301201._esphomelib._tcp.local. (cache-flush)
	txtEntries := svc.TXT
	if svc.GetTXT != nil {
		txtEntries = svc.GetTXT()
	}
	var txtData []byte
	for _, entry := range txtEntries {
		if len(entry) > 255 {
			entry = entry[:255]
		}
		txtData = append(txtData, byte(len(entry)))
		txtData = append(txtData, entry...)
	}
	if len(txtData) == 0 {
		txtData = []byte{0}
	}
	pkt = appendRR(pkt, instFQDN, 16, 0x8001, ttlSec, txtData)

	// 5. A open-p301201.local. -> ip4 (cache-flush)
	pkt = appendRR(pkt, hostFQDN, 1, 0x8001, ttlSec, ip4)

	return pkt
}

// LogStarted logs the mDNS service details.
func LogStarted(svc Service, ip net.IP) {
	log.Printf("mDNS announcing %s.%s.local. (%s:%d)", svc.InstanceName, svc.ServiceType, ip, svc.Port)
}
