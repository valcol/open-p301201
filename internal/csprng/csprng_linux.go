//go:build linux

package csprng

import (
	"io"
	"os"
)

// Read fills b with cryptographically secure random bytes from the Linux kernel CSPRNG (/dev/urandom).
func Read(b []byte) error {
	f, err := os.Open("/dev/urandom")
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.ReadFull(f, b)
	return err
}
