package esphome

import (
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/chacha20poly1305"

	"open-p301201/internal/csprng"
)

const (
	noiseProtocolName = "Noise_NNpsk0_25519_ChaChaPoly_SHA256"
	noiseProtoByte    = 0x01
)

var x25519G = [32]byte{9}

type csprngReader struct{}

func (csprngReader) Read(p []byte) (int, error) {
	if err := csprng.Read(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func x25519ScalarMult(scalar, point []byte) ([32]byte, error) {
	if len(scalar) != 32 || len(point) != 32 {
		return [32]byte{}, errors.New("x25519 requires 32-byte inputs")
	}
	priv, err := ecdh.X25519().NewPrivateKey(scalar)
	if err != nil {
		return [32]byte{}, err
	}
	pub, err := ecdh.X25519().NewPublicKey(point)
	if err != nil {
		return [32]byte{}, err
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return [32]byte{}, err
	}
	var out [32]byte
	copy(out[:], shared)
	return out, nil
}

func x25519Keypair() (priv, pub [32]byte, err error) {
	k, err := ecdh.X25519().GenerateKey(csprngReader{})
	if err != nil {
		return priv, pub, err
	}
	copy(priv[:], k.Bytes())
	copy(pub[:], k.PublicKey().Bytes())
	return priv, pub, nil
}

func aeadSeal(key *[32]byte, nonce *[12]byte, plaintext, ad []byte) []byte {
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		panic(err)
	}
	return aead.Seal(nil, nonce[:], plaintext, ad)
}

func aeadOpen(key *[32]byte, nonce *[12]byte, ciphertext, ad []byte) ([]byte, error) {
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nonce[:], ciphertext, ad)
}

// ==================== Noise_NNpsk0_25519_ChaChaPoly_SHA256 ====================

type noiseCipher struct {
	aead  cipher.AEAD
	nonce uint64
}

func (c *noiseCipher) initKey(k [32]byte) {
	aead, err := chacha20poly1305.New(k[:])
	if err != nil {
		panic(err)
	}
	c.aead = aead
	c.nonce = 0
}

func (c *noiseCipher) nonceBytes() [12]byte {
	var n [12]byte
	binary.LittleEndian.PutUint64(n[4:12], c.nonce)
	return n
}

func (c *noiseCipher) encryptWithAD(ad, pt []byte) ([]byte, error) {
	if c.aead == nil {
		out := make([]byte, len(pt))
		copy(out, pt)
		return out, nil
	}
	if c.nonce == ^uint64(0) {
		return nil, errors.New("noise nonce exhausted")
	}
	n := c.nonceBytes()
	c.nonce++
	return c.aead.Seal(nil, n[:], pt, ad), nil
}

func (c *noiseCipher) decryptWithAD(ad, ct []byte) ([]byte, error) {
	if c.aead == nil {
		out := make([]byte, len(ct))
		copy(out, ct)
		return out, nil
	}
	if c.nonce == ^uint64(0) {
		return nil, errors.New("noise nonce exhausted")
	}
	n := c.nonceBytes()
	pt, err := c.aead.Open(nil, n[:], ct, ad)
	if err != nil {
		return nil, err
	}
	c.nonce++
	return pt, nil
}

func hmacSHA256(key, data []byte) [32]byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	var out [32]byte
	copy(out[:], m.Sum(nil))
	return out
}

func hkdf2(ck, ikm []byte) ([32]byte, [32]byte) {
	temp := hmacSHA256(ck, ikm)
	o1 := hmacSHA256(temp[:], []byte{0x01})
	var in2 [33]byte
	copy(in2[:32], o1[:])
	in2[32] = 0x02
	o2 := hmacSHA256(temp[:], in2[:])
	return o1, o2
}

func hkdf3(ck, ikm []byte) ([32]byte, [32]byte, [32]byte) {
	temp := hmacSHA256(ck, ikm)
	o1 := hmacSHA256(temp[:], []byte{0x01})
	var in2 [33]byte
	copy(in2[:32], o1[:])
	in2[32] = 0x02
	o2 := hmacSHA256(temp[:], in2[:])
	var in3 [33]byte
	copy(in3[:32], o2[:])
	in3[32] = 0x03
	o3 := hmacSHA256(temp[:], in3[:])
	return o1, o2, o3
}

type noiseSymmetric struct {
	ck     [32]byte
	h      [32]byte
	cipher noiseCipher
}

func newNoiseSymmetric(prologue []byte) *noiseSymmetric {
	var st noiseSymmetric
	// protocolName length is 36 > 32 -> h = SHA256(protocolName)
	st.h = sha256.Sum256([]byte(noiseProtocolName))
	st.ck = st.h
	st.mixHash(prologue)
	return &st
}

func (st *noiseSymmetric) mixHash(data []byte) {
	h := sha256.New()
	h.Write(st.h[:])
	h.Write(data)
	copy(st.h[:], h.Sum(nil))
}

func (st *noiseSymmetric) mixKey(ikm []byte) {
	ck, tempK := hkdf2(st.ck[:], ikm)
	st.ck = ck
	st.cipher.initKey(tempK)
}

func (st *noiseSymmetric) mixKeyAndHash(ikm []byte) {
	ck, tempH, tempK := hkdf3(st.ck[:], ikm)
	st.ck = ck
	st.mixHash(tempH[:])
	st.cipher.initKey(tempK)
}

func (st *noiseSymmetric) encryptAndHash(pt []byte) ([]byte, error) {
	ct, err := st.cipher.encryptWithAD(st.h[:], pt)
	if err != nil {
		return nil, err
	}
	st.mixHash(ct)
	return ct, nil
}

func (st *noiseSymmetric) decryptAndHash(ct []byte) ([]byte, error) {
	pt, err := st.cipher.decryptWithAD(st.h[:], ct)
	if err != nil {
		return nil, err
	}
	st.mixHash(ct)
	return pt, nil
}

func (st *noiseSymmetric) split() (c1, c2 *noiseCipher) {
	k1, k2 := hkdf2(st.ck[:], nil)
	c1 = &noiseCipher{}
	c1.initKey(k1)
	c2 = &noiseCipher{}
	c2.initKey(k2)
	return c1, c2
}

// ==================== ESPHome Noise Wire Framing ====================

func readNoiseFrame(r io.Reader) ([]byte, error) {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	if hdr[0] != noiseProtoByte {
		return nil, fmt.Errorf("expected Noise indicator 0x01, got 0x%02x", hdr[0])
	}
	n := int(binary.BigEndian.Uint16(hdr[1:3]))
	if n > 65535 {
		return nil, errors.New("noise frame too large")
	}
	payload := make([]byte, n)
	if n > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return nil, err
		}
	}
	return payload, nil
}

func writeNoiseFrame(w io.Writer, payload []byte) error {
	if len(payload) > 65535 {
		return errors.New("noise frame too large")
	}
	frame := make([]byte, 3+len(payload))
	frame[0] = noiseProtoByte
	binary.BigEndian.PutUint16(frame[1:3], uint16(len(payload)))
	copy(frame[3:], payload)
	_, err := w.Write(frame)
	return err
}

func buildNoisePrologue(clientHello []byte) []byte {
	p := make([]byte, 12+2+len(clientHello))
	copy(p[0:12], "NoiseAPIInit")
	binary.BigEndian.PutUint16(p[12:14], uint16(len(clientHello)))
	copy(p[14:], clientHello)
	return p
}

// serverNoiseHandshake completes ESPHome Noise_NNpsk0_25519_ChaChaPoly_SHA256 responder handshake.
// Called after the initial 0x01 indicator byte has already been read by the caller.
func serverNoiseHandshake(r io.Reader, w io.Writer, psk []byte, serverName, macCompact string) (recvC, sendC *noiseCipher, err error) {
	if len(psk) != 32 {
		return nil, nil, errors.New("noise PSK must be 32 bytes")
	}
	// 1. Read rest of ClientHello frame (2-byte len + payload; 0x01 was already consumed by caller)
	var lenBuf [2]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, nil, err
	}
	chLen := int(binary.BigEndian.Uint16(lenBuf[:]))
	clientHello := make([]byte, chLen)
	if chLen > 0 {
		if _, err := io.ReadFull(r, clientHello); err != nil {
			return nil, nil, err
		}
	}

	// 2. Send ServerHello: [0x01 (chosen_proto)] + serverName + \0 + macCompact + \0
	sh := make([]byte, 0, 1+len(serverName)+1+len(macCompact)+1)
	sh = append(sh, noiseProtoByte)
	sh = append(sh, serverName...)
	sh = append(sh, 0x00)
	sh = append(sh, macCompact...)
	sh = append(sh, 0x00)
	if err := writeNoiseFrame(w, sh); err != nil {
		return nil, nil, err
	}

	// 3. Read Handshake message 1: [0x00] + re(32) + tag(16+)
	msg1Frame, err := readNoiseFrame(r)
	if err != nil {
		return nil, nil, err
	}
	if len(msg1Frame) < 1+32+16 || msg1Frame[0] != 0x00 {
		_ = writeNoiseFrame(w, append([]byte{0x01}, "Handshake message invalid"...))
		return nil, nil, errors.New("invalid noise handshake message 1")
	}
	msg1 := msg1Frame[1:]
	reBytes := msg1[:32]
	ct1 := msg1[32:]

	// Initialize Noise_NNpsk0 state with ESPHome prologue
	st := newNoiseSymmetric(buildNoisePrologue(clientHello))
	// -> psk, e
	st.mixKeyAndHash(psk)
	st.mixHash(reBytes)
	st.mixKey(reBytes) // Noise Rev 34 §9.2: in PSK mode, e also calls MixKey(e)
	if _, err := st.decryptAndHash(ct1); err != nil {
		_ = writeNoiseFrame(w, append([]byte{0x01}, "Handshake MAC failure"...))
		return nil, nil, fmt.Errorf("noise PSK verification failed: %w", err)
	}

	// 4. Generate server ephemeral X25519 keypair and send Handshake message 2 (<- e, ee)
	ePriv, ePub, err := x25519Keypair()
	if err != nil {
		return nil, nil, err
	}
	ePubBytes := ePub[:]

	st.mixHash(ePubBytes)
	st.mixKey(ePubBytes) // PSK mode: e also calls MixKey(e)
	dh, err := x25519ScalarMult(ePriv[:], reBytes)
	if err != nil {
		_ = writeNoiseFrame(w, append([]byte{0x01}, "Invalid client public key"...))
		return nil, nil, err
	}
	st.mixKey(dh[:])

	ct2, err := st.encryptAndHash(nil)
	if err != nil {
		return nil, nil, err
	}
	msg2Frame := make([]byte, 1+len(ePubBytes)+len(ct2))
	msg2Frame[0] = 0x00
	copy(msg2Frame[1:], ePubBytes)
	copy(msg2Frame[1+len(ePubBytes):], ct2)
	if err := writeNoiseFrame(w, msg2Frame); err != nil {
		return nil, nil, err
	}

	// Split: c1 = initiator->responder (server recv), c2 = responder->initiator (server send)
	c1, c2 := st.split()
	return c1, c2, nil
}
