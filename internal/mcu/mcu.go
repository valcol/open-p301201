//go:build linux

package mcu

import (
	"encoding/binary"
	"errors"
	"math"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const mipsCBAUD = 0x100f

type Status struct {
	Version    string  `json:"mcu_version"`
	FoodCover  bool    `json:"food_cover_open"`
	PTZAngle   float64 `json:"ptz_angle"`
	PTZMoving  bool    `json:"ptz_moving"`
	PTZBorder  int     `json:"ptz_border"`
	Connected  bool    `json:"mcu_connected"`
	LastUpdate int64   `json:"last_update"`
}

type Frame struct {
	PktType byte
	Op      byte
	Payload []byte
}

type Client struct {
	mu       sync.Mutex
	statusMu sync.RWMutex
	fd       int
	status   Status
	onEvt    func(Frame)
}

func Open(devPath string) (*Client, error) {
	fd, err := syscall.Open(devPath, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		syscall.Close(fd)
		return nil, errno
	}
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	t.Cflag &^= syscall.CSIZE | syscall.PARENB | syscall.CSTOPB | mipsCBAUD
	t.Cflag |= syscall.CS8 | syscall.CREAD | syscall.CLOCAL | syscall.B115200
	t.Cc[syscall.VMIN] = 0
	t.Cc[syscall.VTIME] = 1
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		syscall.Close(fd)
		return nil, errno
	}
	return &Client{fd: fd}, nil
}

func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fd >= 0 {
		syscall.Close(c.fd)
		c.fd = -1
	}
}

func (c *Client) Status() Status {
	c.statusMu.RLock()
	defer c.statusMu.RUnlock()
	return c.status
}

func (c *Client) drainLocked() {
	buf := make([]byte, 256)
	for {
		n, err := syscall.Read(c.fd, buf)
		if n <= 0 || err != nil {
			break
		}
	}
}

func (c *Client) writeLocked(pkt []byte) error {
	for len(pkt) > 0 {
		n, err := syscall.Write(c.fd, pkt)
		if err == syscall.EAGAIN {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		pkt = pkt[n:]
	}
	return nil
}

func (c *Client) readFramesLocked(timeout time.Duration, targetOp byte) (*Frame, []Frame) {
	deadline := time.Now().Add(timeout)
	var raw []byte
	buf := make([]byte, 256)
	var frames []Frame

	parseAll := func() *Frame {
		var matched *Frame
		for len(raw) >= 4 {
			bodyLen := int(binary.LittleEndian.Uint16(raw[0:2]))
			if bodyLen < 2 || bodyLen > 512 {
				// Resync on malformed length
				raw = raw[1:]
				continue
			}
			if len(raw) < bodyLen+2 {
				break
			}
			body := raw[2 : 2+bodyLen]
			f := Frame{
				PktType: body[0],
				Op:      body[1],
				Payload: append([]byte(nil), body[2:]...),
			}
			raw = raw[2+bodyLen:]
			frames = append(frames, f)
			c.applyFrameLocked(f)
			if f.PktType == 0x91 && f.Op == targetOp {
				cp := f
				matched = &cp
			}
		}
		return matched
	}

	for time.Now().Before(deadline) {
		n, err := syscall.Read(c.fd, buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			if m := parseAll(); m != nil {
				return m, frames
			}
			time.Sleep(4 * time.Millisecond)
			continue
		}
		if err != nil && err != syscall.EAGAIN {
			break
		}
		time.Sleep(4 * time.Millisecond)
	}
	return parseAll(), frames
}

func (c *Client) applyFrameLocked(f Frame) {
	if f.PktType != 0x91 {
		return
	}
	c.statusMu.Lock()
	defer c.statusMu.Unlock()
	c.status.Connected = true
	c.status.LastUpdate = time.Now().Unix()
	switch f.Op {
	case 0xcc:
		c.status.Version = strings.TrimRight(string(f.Payload), "\x00 ")
	case 0xc4:
		if len(f.Payload) >= 1 {
			c.status.FoodCover = f.Payload[0] != 0
		}
	case 0xc5:
		if len(f.Payload) >= 1 {
			c.status.PTZBorder = int(f.Payload[0])
		}
	case 0xcf:
		if len(f.Payload) >= 3 {
			cdeg := binary.LittleEndian.Uint16(f.Payload[0:2])
			c.status.PTZAngle = float64(cdeg) / 100.0
			c.status.PTZMoving = f.Payload[2] != 0
		}
	case 0xd0:
		if len(f.Payload) >= 1 {
			c.status.PTZMoving = f.Payload[0] != 0
		}
	}
}

func (c *Client) QueryVersion() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drainLocked()
	if err := c.writeLocked([]byte{0xe9, 0xff, 0xcc}); err != nil {
		return "", err
	}
	f, _ := c.readFramesLocked(600*time.Millisecond, 0xcc)
	if f == nil {
		return "", errors.New("timeout querying MCU version")
	}
	return c.status.Version, nil
}

func (c *Client) queryOp(op byte, timeout time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.drainLocked()
	_ = c.writeLocked([]byte{0xe9, 0xff, op})
	c.readFramesLocked(timeout, op)
}

func (c *Client) PollQuickPTZ() Status {
	c.queryOp(0xcf, 150*time.Millisecond)
	return c.Status()
}

func (c *Client) CheckFoodCoverOpen() bool {
	c.queryOp(0xc4, 150*time.Millisecond)
	return c.Status().FoodCover
}

func (c *Client) PollStatus() Status {
	if c.Status().Version == "" {
		c.queryOp(0xcc, 300*time.Millisecond)
	}
	c.queryOp(0xc4, 150*time.Millisecond)
	c.queryOp(0xcf, 150*time.Millisecond)
	return c.Status()
}

func (c *Client) SetPTZAngle(deg float64) error {
	if deg < 0 {
		deg = 0
	}
	if deg > 270 {
		deg = 270
	}
	cdeg := uint16(deg * 100.0)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.writeLocked([]byte{0xe9, 0xff, 0xcd, byte(cdeg & 0xff), byte((cdeg >> 8) & 0xff)}); err != nil {
		return err
	}
	c.statusMu.Lock()
	c.status.PTZMoving = true
	c.statusMu.Unlock()
	return nil
}

func (c *Client) PTZLeft() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.writeLocked([]byte{0xe9, 0xff, 0xc0}); err != nil {
		return err
	}
	c.statusMu.Lock()
	c.status.PTZMoving = true
	c.statusMu.Unlock()
	return nil
}

func (c *Client) PTZRight() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.writeLocked([]byte{0xe9, 0xff, 0xc1}); err != nil {
		return err
	}
	c.statusMu.Lock()
	c.status.PTZMoving = true
	c.statusMu.Unlock()
	return nil
}

func (c *Client) PTZStop() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writeLocked([]byte{0xe9, 0xff, 0xc2})
}

// WaitPTZSettled polls the MCU every 200ms until the motor stops moving and the angle settles (or timeout).
// If targetDeg >= 0, it waits until either !PTZMoving & stable or within 2.5 deg while stopped.
func (c *Client) WaitPTZSettled(targetDeg float64, timeout time.Duration, onTick func(Status)) Status {
	deadline := time.Now().Add(timeout)
	prevAngle := c.Status().PTZAngle
	stableCount := 0
	// Give the stepper a short moment to start stepping before judging stability
	time.Sleep(220 * time.Millisecond)
	for time.Now().Before(deadline) {
		st := c.PollQuickPTZ()
		if onTick != nil {
			onTick(st)
		}
		moved := math.Abs(st.PTZAngle-prevAngle) >= 0.4
		prevAngle = st.PTZAngle
		if !st.PTZMoving && !moved {
			stableCount++
			if targetDeg >= 0 && math.Abs(st.PTZAngle-targetDeg) <= 2.5 {
				return st
			}
			if stableCount >= 2 {
				return st
			}
		} else {
			stableCount = 0
		}
		time.Sleep(200 * time.Millisecond)
	}
	st := c.PollQuickPTZ()
	if onTick != nil {
		onTick(st)
	}
	return st
}

func (c *Client) Throw(count int) (bool, error) {
	if count < 1 {
		count = 1
	}
	if count > 5 {
		count = 5
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// Check cover first
	c.drainLocked()
	_ = c.writeLocked([]byte{0xe9, 0xff, 0xc4})
	c.readFramesLocked(300*time.Millisecond, 0xc4)
	if c.status.FoodCover {
		return false, errors.New("food cover is open")
	}
	c.drainLocked()
	if err := c.writeLocked([]byte{0xe9, 0xff, 0xc3, byte(count)}); err != nil {
		return false, err
	}
	timeout := time.Duration(4+count*2) * time.Second
	f, _ := c.readFramesLocked(timeout, 0xc3)
	if f == nil || len(f.Payload) < 1 {
		return false, errors.New("timeout waiting throw confirmation")
	}
	return f.Payload[0] != 0, nil
}
