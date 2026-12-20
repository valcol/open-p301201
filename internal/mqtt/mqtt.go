package mqtt

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

type Config struct {
	Host      string
	Port      int
	User      string
	Pass      string
	ClientID  string
	WillTopic string
	WillMsg   string
	KeepAlive uint16
}

type Client struct {
	cfg       Config
	onMsg     func(topic, payload string)
	onConnect func()

	mu        sync.Mutex
	conn      net.Conn
	connected bool
	stopCh    chan struct{}
	pktID     uint16
}

func New(cfg Config, onConnect func(), onMsg func(topic, payload string)) *Client {
	if cfg.Port == 0 {
		cfg.Port = 1883
	}
	if cfg.KeepAlive == 0 {
		cfg.KeepAlive = 30
	}
	if cfg.ClientID == "" {
		cfg.ClientID = "open_p301201"
	}
	return &Client{
		cfg:       cfg,
		onConnect: onConnect,
		onMsg:     onMsg,
		stopCh:    make(chan struct{}),
	}
}

func (c *Client) Start() {
	go c.loop()
}

func (c *Client) Stop() {
	select {
	case <-c.stopCh:
	default:
		close(c.stopCh)
	}
	c.mu.Lock()
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	c.connected = false
	c.mu.Unlock()
}

func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connected
}

func encodeRemainingLen(n int) []byte {
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return out
}

func encodeStr(s string) []byte {
	b := make([]byte, 2+len(s))
	binary.BigEndian.PutUint16(b[0:2], uint16(len(s)))
	copy(b[2:], s)
	return b
}

func readRemainingLen(r *bufio.Reader) (int, error) {
	mult := 1
	val := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		val += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			return val, nil
		}
		mult *= 128
	}
	return 0, errors.New("malformed mqtt remaining length")
}

func (c *Client) writePacket(pkt []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		return errors.New("not connected")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := c.conn.Write(pkt)
	return err
}

func (c *Client) Publish(topic, payload string, retain bool) error {
	var body []byte
	body = append(body, encodeStr(topic)...)
	body = append(body, []byte(payload)...)
	hdr := byte(0x30) // PUBLISH QoS 0
	if retain {
		hdr |= 0x01
	}
	var pkt []byte
	pkt = append(pkt, hdr)
	pkt = append(pkt, encodeRemainingLen(len(body))...)
	pkt = append(pkt, body...)
	return c.writePacket(pkt)
}

func (c *Client) Subscribe(topics ...string) error {
	c.mu.Lock()
	c.pktID++
	id := c.pktID
	c.mu.Unlock()

	var body []byte
	body = append(body, byte(id>>8), byte(id&0xff))
	for _, t := range topics {
		body = append(body, encodeStr(t)...)
		body = append(body, 0x00) // QoS 0
	}
	var pkt []byte
	pkt = append(pkt, 0x82) // SUBSCRIBE
	pkt = append(pkt, encodeRemainingLen(len(body))...)
	pkt = append(pkt, body...)
	return c.writePacket(pkt)
}

func (c *Client) connectOnce() error {
	addr := fmt.Sprintf("%s:%d", c.cfg.Host, c.cfg.Port)
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return err
	}

	// Build MQTT 3.1.1 CONNECT
	var vh []byte
	vh = append(vh, encodeStr("MQTT")...)
	vh = append(vh, 0x04) // level 4 = 3.1.1
	var flags byte = 0x02 // clean session
	var payload []byte
	payload = append(payload, encodeStr(c.cfg.ClientID)...)
	if c.cfg.WillTopic != "" {
		flags |= 0x04 | 0x20 // will flag + will retain
		payload = append(payload, encodeStr(c.cfg.WillTopic)...)
		payload = append(payload, encodeStr(c.cfg.WillMsg)...)
	}
	if c.cfg.User != "" {
		flags |= 0x80
		payload = append(payload, encodeStr(c.cfg.User)...)
		if c.cfg.Pass != "" {
			flags |= 0x40
			payload = append(payload, encodeStr(c.cfg.Pass)...)
		}
	}
	vh = append(vh, flags)
	vh = append(vh, byte(c.cfg.KeepAlive>>8), byte(c.cfg.KeepAlive&0xff))

	body := append(vh, payload...)
	var pkt []byte
	pkt = append(pkt, 0x10)
	pkt = append(pkt, encodeRemainingLen(len(body))...)
	pkt = append(pkt, body...)

	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write(pkt); err != nil {
		conn.Close()
		return err
	}

	br := bufio.NewReader(conn)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	hdr, err := br.ReadByte()
	if err != nil {
		conn.Close()
		return err
	}
	rlen, err := readRemainingLen(br)
	if err != nil || hdr != 0x20 || rlen != 2 {
		conn.Close()
		return errors.New("invalid CONNACK")
	}
	ack := make([]byte, 2)
	if _, err := io.ReadFull(br, ack); err != nil || ack[1] != 0 {
		conn.Close()
		return fmt.Errorf("MQTT CONNACK rejected code=%d", ack[1])
	}

	select {
	case <-c.stopCh:
		conn.Close()
		return nil
	default:
	}

	c.mu.Lock()
	c.conn = conn
	c.connected = true
	c.mu.Unlock()

	if c.onConnect != nil {
		c.onConnect()
	}

	// Keepalive ping goroutine
	pingStop := make(chan struct{})
	defer close(pingStop)
	pingSec := c.cfg.KeepAlive / 2
	if pingSec < 1 {
		pingSec = 1
	}
	go func() {
		tk := time.NewTicker(time.Duration(pingSec) * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-pingStop:
				return
			case <-c.stopCh:
				return
			case <-tk.C:
				_ = c.writePacket([]byte{0xc0, 0x00}) // PINGREQ
			}
		}
	}()

	// Read loop
	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Duration(c.cfg.KeepAlive*2) * time.Second))
		b, err := br.ReadByte()
		if err != nil {
			break
		}
		rem, err := readRemainingLen(br)
		if err != nil || rem < 0 || rem > 65536 {
			break
		}
		buf := make([]byte, rem)
		if rem > 0 {
			if _, err := io.ReadFull(br, buf); err != nil {
				break
			}
		}
		ptype := b >> 4
		if ptype == 3 && len(buf) >= 2 { // PUBLISH
			tlen := int(binary.BigEndian.Uint16(buf[0:2]))
			if 2+tlen <= len(buf) {
				topic := string(buf[2 : 2+tlen])
				pos := 2 + tlen
				qos := (b >> 1) & 0x03
				if qos > 0 && pos+2 <= len(buf) {
					pos += 2
				}
				msg := string(buf[pos:])
				if c.onMsg != nil {
					go c.onMsg(topic, msg)
				}
			}
		}
	}

	c.mu.Lock()
	if c.conn == conn {
		c.conn = nil
		c.connected = false
	}
	c.mu.Unlock()
	_ = conn.Close()
	return nil
}

func (c *Client) loop() {
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		if c.cfg.Host != "" {
			_ = c.connectOnce()
		}
		select {
		case <-c.stopCh:
			return
		case <-time.After(5 * time.Second):
		}
	}
}
