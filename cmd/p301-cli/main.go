//go:build linux

package main

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

type MCU struct {
	fd int
}

func openMCU(path string) (*MCU, error) {
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var t syscall.Termios
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCGETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		syscall.Close(fd)
		return nil, errno
	}
	// Raw 115200 8N1
	t.Iflag &^= syscall.IGNBRK | syscall.BRKINT | syscall.PARMRK | syscall.ISTRIP | syscall.INLCR | syscall.IGNCR | syscall.ICRNL | syscall.IXON | syscall.IXOFF
	t.Oflag &^= syscall.OPOST
	t.Lflag &^= syscall.ECHO | syscall.ECHONL | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	const mipsCBAUD = 0x100f
	t.Cflag &^= syscall.CSIZE | syscall.PARENB | syscall.CSTOPB | mipsCBAUD
	t.Cflag |= syscall.CS8 | syscall.CREAD | syscall.CLOCAL | syscall.B115200
	t.Cc[syscall.VMIN] = 0
	t.Cc[syscall.VTIME] = 1
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), syscall.TCSETS, uintptr(unsafe.Pointer(&t))); errno != 0 {
		syscall.Close(fd)
		return nil, errno
	}
	// Clear O_NONBLOCK for timed polling or keep nonblock + sleep loop
	return &MCU{fd: fd}, nil
}

func (m *MCU) Close() {
	syscall.Close(m.fd)
}

func (m *MCU) drain() {
	buf := make([]byte, 256)
	for {
		n, err := syscall.Read(m.fd, buf)
		if n <= 0 || err != nil {
			break
		}
	}
}

func (m *MCU) send(pkt []byte) error {
	for len(pkt) > 0 {
		n, err := syscall.Write(m.fd, pkt)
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

type Frame struct {
	PktType byte
	Op      byte
	Payload []byte
}

func (m *MCU) readFrames(timeout time.Duration) []Frame {
	deadline := time.Now().Add(timeout)
	var raw []byte
	buf := make([]byte, 256)
	for time.Now().Before(deadline) {
		n, err := syscall.Read(m.fd, buf)
		if n > 0 {
			raw = append(raw, buf[:n]...)
			// Give a short window for rest of frame
			time.Sleep(20 * time.Millisecond)
			continue
		}
		if err != nil && err != syscall.EAGAIN {
			break
		}
		if len(raw) >= 4 {
			bodyLen := int(binary.LittleEndian.Uint16(raw[0:2]))
			if len(raw) >= bodyLen+2 {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	var frames []Frame
	for len(raw) >= 4 {
		bodyLen := int(binary.LittleEndian.Uint16(raw[0:2]))
		if bodyLen < 2 || len(raw) < bodyLen+2 {
			fmt.Printf("  [raw partial: %s]\n", hex.EncodeToString(raw))
			break
		}
		body := raw[2 : 2+bodyLen]
		frames = append(frames, Frame{
			PktType: body[0],
			Op:      body[1],
			Payload: append([]byte(nil), body[2:]...),
		})
		raw = raw[2+bodyLen:]
	}
	return frames
}

func (m *MCU) query(tx []byte, expectOp byte, timeout time.Duration) (*Frame, []Frame, error) {
	m.drain()
	if err := m.send(tx); err != nil {
		return nil, nil, err
	}
	frames := m.readFrames(timeout)
	for i := range frames {
		if frames[i].PktType == 0x91 && frames[i].Op == expectOp {
			return &frames[i], frames, nil
		}
	}
	return nil, frames, nil
}

func readADC0() string {
	fd, err := syscall.Open("/dev/jz_adc_aux_0", syscall.O_RDONLY, 0)
	if err != nil {
		return fmt.Sprintf("open err: %v", err)
	}
	defer syscall.Close(fd)
	// JZ ADC aux ioctl: ADC_ENABLE=0xc000fa01? Try plain read first (Ingenic jz_adc_aux returns int32 or uint32 on read after enable)
	var val uint32
	// Enable ADC channel: IOCTL 0 (ADC_ENABLE = 0) and read 4 bytes
	buf := make([]byte, 4)
	n, err := syscall.Read(fd, buf)
	if err != nil {
		return fmt.Sprintf("read err: %v", err)
	}
	if n == 4 {
		val = binary.LittleEndian.Uint32(buf)
		return fmt.Sprintf("%d", val)
	}
	return fmt.Sprintf("len=%d hex=%s", n, hex.EncodeToString(buf[:n]))
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("Usage: p301-cli <status|ptz <0..270>|left|right|stop|throw <1..5>|rmmod <mod...>>")
		os.Exit(1)
	}
	mcu, err := openMCU("/dev/ttyS0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "open /dev/ttyS0 failed: %v\n", err)
		os.Exit(1)
	}
	defer mcu.Close()

	switch os.Args[1] {
	case "status":
		if f, all, err := mcu.query([]byte{0xe9, 0xff, 0xcc}, 0xcc, 800*time.Millisecond); err == nil && f != nil {
			ver := strings.TrimRight(string(f.Payload), "\x00 ")
			fmt.Printf("MCU Version : %q (raw=%s)\n", ver, hex.EncodeToString(f.Payload))
		} else {
			fmt.Printf("MCU Version : no reply (err=%v all=%+v)\n", err, all)
		}
		if f, all, err := mcu.query([]byte{0xe9, 0xff, 0xc4}, 0xc4, 800*time.Millisecond); err == nil && f != nil && len(f.Payload) >= 1 {
			state := "CLOSED (0)"
			if f.Payload[0] != 0 {
				state = "OPEN (1)"
			}
			fmt.Printf("Food Cover  : %s\n", state)
		} else {
			fmt.Printf("Food Cover  : no reply (err=%v all=%+v)\n", err, all)
		}
		if f, all, err := mcu.query([]byte{0xe9, 0xff, 0xcf}, 0xcf, 800*time.Millisecond); err == nil && f != nil && len(f.Payload) >= 3 {
			ang := binary.LittleEndian.Uint16(f.Payload[0:2])
			mov := f.Payload[2]
			fmt.Printf("PTZ Angle   : %.2f deg (raw=%d, moving=%d)\n", float64(ang)/100.0, ang, mov)
		} else {
			fmt.Printf("PTZ Angle   : no reply (err=%v all=%+v)\n", err, all)
		}
		if f, all, err := mcu.query([]byte{0xe9, 0xff, 0xc5}, 0xc5, 800*time.Millisecond); err == nil && f != nil && len(f.Payload) >= 1 {
			fmt.Printf("PTZ Border  : %d\n", f.Payload[0])
		} else {
			fmt.Printf("PTZ Border  : no reply (err=%v all=%+v)\n", err, all)
		}
		fmt.Printf("SARADC Ch0  : %s\n", readADC0())

	case "ptz":
		if len(os.Args) < 3 {
			fmt.Println("need angle 0..270")
			os.Exit(1)
		}
		ang, _ := strconv.Atoi(os.Args[2])
		if ang < 0 || ang > 270 {
			fmt.Println("angle must be 0..270")
			os.Exit(1)
		}
		cdeg := ang * 100
		pkt := []byte{0xe9, 0xff, 0xcd, byte(cdeg & 0xff), byte((cdeg >> 8) & 0xff)}
		if err := mcu.send(pkt); err != nil {
			fmt.Fprintf(os.Stderr, "send err: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("PTZ set to %d deg (cdeg=%d, tx=%s)\n", ang, cdeg, hex.EncodeToString(pkt))

	case "rmmod":
		for _, mod := range os.Args[2:] {
			b := append([]byte(mod), 0)
			_, _, errno := syscall.Syscall(syscall.SYS_DELETE_MODULE, uintptr(unsafe.Pointer(&b[0])), 0, 0)
			if errno != 0 {
				fmt.Fprintf(os.Stderr, "rmmod %s failed: %v\n", mod, errno)
			} else {
				fmt.Printf("rmmod %s OK\n", mod)
			}
		}

	case "left":
		_ = mcu.send([]byte{0xe9, 0xff, 0xc0})
		fmt.Println("PTZ left")
	case "right":
		_ = mcu.send([]byte{0xe9, 0xff, 0xc1})
		fmt.Println("PTZ right")
	case "stop":
		_ = mcu.send([]byte{0xe9, 0xff, 0xc2})
		fmt.Println("PTZ stop")

	case "throw":
		n := 1
		if len(os.Args) >= 3 {
			n, _ = strconv.Atoi(os.Args[2])
		}
		if n < 1 || n > 5 {
			fmt.Println("count must be 1..5")
			os.Exit(1)
		}
		fmt.Printf("Throwing %d treat(s)...\n", n)
		f, all, err := mcu.query([]byte{0xe9, 0xff, 0xc3, byte(n)}, 0xc3, 8*time.Second)
		if err != nil {
			fmt.Fprintf(os.Stderr, "throw err: %v\n", err)
			os.Exit(1)
		}
		if f != nil && len(f.Payload) >= 1 {
			fmt.Printf("Throw result: %d (1=OK, 0=FAIL)\n", f.Payload[0])
		} else {
			fmt.Printf("Throw reply : timeout/other (%+v)\n", all)
		}
	default:
		fmt.Println("unknown command")
		os.Exit(1)
	}
}
