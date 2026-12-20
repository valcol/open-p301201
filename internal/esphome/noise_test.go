package esphome

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"net"
	"testing"
)

func TestX25519RFC7748(t *testing.T) {
	// Official RFC 7748 §6.1 Diffie-Hellman test vectors
	aPriv, _ := hex.DecodeString("77076d0a7318a57d3c16c17251b26645df4c2f87ebc0992ab177fba51db92c2a")
	aPubWant, _ := hex.DecodeString("8520f0098930a754748b7ddcb43ef75a0dbf3a0d26381af4eba4a98eaa9b4e6a")
	bPriv, _ := hex.DecodeString("5dab087e624a8a4b79e17f8b83800ee66f3bb1292618b6fd1c2f8b27ff88e0eb")
	bPubWant, _ := hex.DecodeString("de9edb7d7b7dc1b4d35b61c2ece435373f8343c85b78674dadfc7e146f882b4f")
	sharedWant, _ := hex.DecodeString("4a5d9d5ba4ce2de1728e3bf480350f25e07e21c947d19e3376f09b3c1e161742")

	aPub, err := x25519ScalarMult(aPriv, x25519G[:])
	if err != nil || !bytes.Equal(aPub[:], aPubWant) {
		t.Fatalf("Alice pub mismatch: err=%v got=%x", err, aPub)
	}
	bPub, err := x25519ScalarMult(bPriv, x25519G[:])
	if err != nil || !bytes.Equal(bPub[:], bPubWant) {
		t.Fatalf("Bob pub mismatch: err=%v got=%x", err, bPub)
	}
	s1, err := x25519ScalarMult(aPriv, bPub[:])
	if err != nil || !bytes.Equal(s1[:], sharedWant) {
		t.Fatalf("Shared secret (A->B) mismatch: err=%v got=%x", err, s1)
	}
	s2, err := x25519ScalarMult(bPriv, aPub[:])
	if err != nil || !bytes.Equal(s2[:], sharedWant) {
		t.Fatalf("Shared secret (B->A) mismatch: err=%v got=%x", err, s2)
	}
}

func TestChaCha20Poly1305RFC8439(t *testing.T) {
	// Official RFC 8439 §2.8.2 test vector
	keyB, _ := hex.DecodeString("808182838485868788898a8b8c8d8e8f909192939495969798999a9b9c9d9e9f")
	nonceB, _ := hex.DecodeString("070000004041424344454647")
	aad, _ := hex.DecodeString("50515253c0c1c2c3c4c5c6c7")
	pt := []byte("Ladies and Gentlemen of the class of '99: If I could offer you only one tip for the future, sunscreen would be it.")
	wantCT, _ := hex.DecodeString(
		"d31a8d34648e60db7b86afbc53ef7ec2a4aded51296e08fea9e2b5a736ee62d6" +
			"3dbea45e8ca9671282fafb69da92728b1a71de0a9e060b2905d6a5b67ecd3b36" +
			"92ddbd7f2d778b8c9803aee328091b58fab324e4fad675945585808b4831d7bc" +
			"3ff4def08e4b7a9de576d26586cec64b6116",
	)
	wantTag, _ := hex.DecodeString("1ae10b594f09e26a7e902ecbd0600691")

	var key [32]byte
	var nonce [12]byte
	copy(key[:], keyB)
	copy(nonce[:], nonceB)

	got := aeadSeal(&key, &nonce, pt, aad)
	want := append(append([]byte{}, wantCT...), wantTag...)
	if !bytes.Equal(got, want) {
		t.Fatalf("RFC 8439 seal mismatch:\ngot:  %x\nwant: %x", got, want)
	}
	opened, err := aeadOpen(&key, &nonce, got, aad)
	if err != nil || !bytes.Equal(opened, pt) {
		t.Fatalf("RFC 8439 open mismatch: err=%v pt=%q", err, opened)
	}
	// Tamper one bit -> must fail
	got[len(got)-1] ^= 0x01
	if _, err := aeadOpen(&key, &nonce, got, aad); err == nil {
		t.Fatal("expected tampered ciphertext to fail authentication")
	}
}

// clientNoiseHandshake performs the initiator side of ESPHome Noise_NNpsk0_25519_ChaChaPoly_SHA256.
func clientNoiseHandshake(t *testing.T, c net.Conn, psk []byte) (sendC, recvC *noiseCipher, err error) {
	t.Helper()
	// 1. Send ClientHello (empty)
	if err := writeNoiseFrame(c, nil); err != nil {
		return nil, nil, err
	}
	// 2. Read ServerHello
	sh, err := readNoiseFrame(c)
	if err != nil {
		return nil, nil, err
	}
	if len(sh) < 3 || sh[0] != noiseProtoByte {
		t.Fatalf("unexpected ServerHello: %x", sh)
	}

	// 3. Initiator Handshake message 1 (-> psk, e)
	st := newNoiseSymmetric(buildNoisePrologue(nil))
	st.mixKeyAndHash(psk)
	ePriv, ePub, err := x25519Keypair()
	if err != nil {
		return nil, nil, err
	}
	ePubBytes := ePub[:]
	st.mixHash(ePubBytes)
	st.mixKey(ePubBytes)
	ct1, err := st.encryptAndHash(nil)
	if err != nil {
		return nil, nil, err
	}
	msg1 := make([]byte, 1+len(ePubBytes)+len(ct1))
	msg1[0] = 0x00
	copy(msg1[1:], ePubBytes)
	copy(msg1[1+len(ePubBytes):], ct1)
	if err := writeNoiseFrame(c, msg1); err != nil {
		return nil, nil, err
	}

	// 4. Read Responder Handshake message 2 (<- e, ee)
	msg2Frame, err := readNoiseFrame(c)
	if err != nil {
		return nil, nil, err
	}
	if len(msg2Frame) < 1+32+16 || msg2Frame[0] != 0x00 {
		return nil, nil, errHandshakeRejected
	}
	reBytes := msg2Frame[1:33]
	ct2 := msg2Frame[33:]
	st.mixHash(reBytes)
	st.mixKey(reBytes)
	dh, err := x25519ScalarMult(ePriv[:], reBytes)
	if err != nil {
		return nil, nil, err
	}
	st.mixKey(dh[:])
	if _, err := st.decryptAndHash(ct2); err != nil {
		return nil, nil, err
	}
	c1, c2 := st.split()
	return c1, c2, nil
}

var errHandshakeRejected = bytes.ErrTooLarge // sentinel for test

func sendEncFrame(t *testing.T, c net.Conn, sendC *noiseCipher, msgType uint16, payload []byte) {
	t.Helper()
	pt := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint16(pt[0:2], msgType)
	binary.BigEndian.PutUint16(pt[2:4], uint16(len(payload)))
	copy(pt[4:], payload)
	ct, err := sendC.encryptWithAD(nil, pt)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if err := writeNoiseFrame(c, ct); err != nil {
		t.Fatalf("writeNoiseFrame: %v", err)
	}
}

func readEncFrame(t *testing.T, c net.Conn, recvC *noiseCipher) (uint16, []byte) {
	t.Helper()
	ct, err := readNoiseFrame(c)
	if err != nil {
		t.Fatalf("readNoiseFrame: %v", err)
	}
	pt, err := recvC.decryptWithAD(nil, ct)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if len(pt) < 4 {
		t.Fatalf("decrypted frame too short: %d", len(pt))
	}
	mt := binary.BigEndian.Uint16(pt[0:2])
	pl := int(binary.BigEndian.Uint16(pt[2:4]))
	if 4+pl > len(pt) {
		t.Fatalf("invalid inner payload length %d > %d", pl, len(pt)-4)
	}
	return mt, pt[4 : 4+pl]
}

func TestESPHomeNoiseEncryptionAndRejection(t *testing.T) {
	psk := make([]byte, 32)
	_, _ = rand.Read(psk)

	var threw bool
	srv := NewServer(DeviceMeta{
		Name:         "open-p301201",
		FriendlyName: "Open-P301201 Pet Camera",
		MAC:          "02:50:33:30:31:01",
		Model:        "P301201",
		Manufacturer: "Open-P301201",
		Version:      "2025.12.0",
		WebPort:      8080,
	}, Callbacks{
		GetState: func() State {
			return State{MCUVersion: "V1.0.6", AvailableSounds: []string{"treat_chime.wav"}}
		},
		Throw: func(n int) { threw = true },
	})
	srv.SetNoisePSK(psk)

	// 1. Plaintext (0x00) connection must be rejected immediately
	p1, p2 := net.Pipe()
	go srv.handleClient(p2)
	_, _ = p1.Write([]byte{0x00, 0x00, 0x01})
	if _, _, err := readFrame(bufio.NewReader(p1)); err == nil {
		t.Fatal("expected plaintext connection to be rejected when Noise PSK is active")
	}
	_ = p1.Close()

	// 2. Wrong PSK must be rejected
	wrongPSK := make([]byte, 32)
	copy(wrongPSK, psk)
	wrongPSK[0] ^= 0xff
	w1, w2 := net.Pipe()
	go srv.handleClient(w2)
	if _, _, err := clientNoiseHandshake(t, w1, wrongPSK); err == nil {
		t.Fatal("expected wrong PSK handshake to fail")
	}
	_ = w1.Close()

	// 3. Correct PSK completes handshake, lists 18 entities, and runs command
	c1, c2 := net.Pipe()
	defer c1.Close()
	go srv.handleClient(c2)

	sendC, recvC, err := clientNoiseHandshake(t, c1, psk)
	if err != nil {
		t.Fatalf("valid PSK handshake failed: %v", err)
	}
	sendEncFrame(t, c1, sendC, msgHelloRequest, pbString(nil, 1, "ha"))
	mt, _ := readEncFrame(t, c1, recvC)
	if mt != msgHelloResponse {
		t.Fatalf("expected HelloResponse(2), got %d", mt)
	}
	sendEncFrame(t, c1, sendC, msgListEntitiesRequest, nil)
	count := 0
	for {
		mt, _ = readEncFrame(t, c1, recvC)
		if mt == msgListEntitiesDoneResponse {
			break
		}
		count++
	}
	if count != 27 {
		t.Fatalf("expected 27 encrypted entities, got %d", count)
	}
	var btn []byte
	btn = pbFixed32(btn, 1, keyThrow1)
	sendEncFrame(t, c1, sendC, msgButtonCommandRequest, btn)
	sendEncFrame(t, c1, sendC, msgPingRequest, nil)
	mt, _ = readEncFrame(t, c1, recvC)
	if mt != msgPingResponse {
		t.Fatalf("expected PingResponse(8), got %d", mt)
	}
	_ = threw
}
