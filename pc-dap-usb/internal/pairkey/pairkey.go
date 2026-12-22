package pairkey

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/curve25519"
)

const (
	Salt            = "esp32-daplink/tailcat/pair-key/v1"
	DiscoKeyLabel   = "github.com/tailscale/tailcat disco key v1"
	PBKDF2Iters     = 16384
	MinLength       = 6
	MaxLength       = 127 // Firmware reserves one byte of its 128-byte buffer for NUL.
	DefaultDERPHost = "tc304a.ipn.dev"
	DefaultDERPPort = 443
	DefaultSTUNPort = 3478
)

// Options specifies the DERP/STUN server parameters embedded into the derived invite.
// They must match the probe's wifi.txt (leave zero/empty for default official DERP).
type Options struct {
	DERPHost   string
	DERPPort   uint16
	STUNPort   uint16
	VerifyCert bool
}

// DefaultOptions returns options matching an ESP32-S3 with only ssid=/pass=/pair_key= in wifi.txt.
func DefaultOptions() Options {
	return Options{
		DERPHost:   DefaultDERPHost,
		DERPPort:   DefaultDERPPort,
		STUNPort:   DefaultSTUNPort,
		VerifyCert: true,
	}
}

func trimASCIIWhitespace(s string) string {
	return strings.Trim(s, " \t\r\n")
}

func clampCurve25519(priv *[32]byte) {
	priv[0] &= 248
	priv[31] &= 127
	priv[31] |= 64
}

// DeriveRawKeys replicates esp32s3-idf/components/tailcat_esp/src/tc_cbor_invite.c
// tc_derive_keys_from_pair_key() + regenerate_derived_and_invite() bit-for-bit.
func DeriveRawKeys(pairKey string) (nodePriv, nodePub, discoPub, psk [32]byte, err error) {
	trimmed := trimASCIIWhitespace(pairKey)
	if strings.ContainsAny(trimmed, "\r\n") {
		return nodePriv, nodePub, discoPub, psk, errors.New("配对口令不能包含换行符")
	}
	if len(trimmed) < MinLength || len(trimmed) > MaxLength {
		return nodePriv, nodePub, discoPub, psk, fmt.Errorf("配对口令长度须为 %d 到 %d 个 UTF-8 字节", MinLength, MaxLength)
	}

	pw := []byte(trimmed)
	salt := []byte(Salt)
	var dk [64]byte

	for block := uint32(1); block <= 2; block++ {
		var beBlk [4]byte
		binary.BigEndian.PutUint32(beBlk[:], block)

		mac := hmac.New(sha256.New, pw)
		mac.Write(salt)
		mac.Write(beBlk[:])
		u := mac.Sum(nil)

		outSlice := dk[(block-1)*32 : block*32]
		copy(outSlice, u)

		buf := make([]byte, 0, 32)
		for iter := 1; iter < PBKDF2Iters; iter++ {
			mac.Reset()
			mac.Write(u)
			u = mac.Sum(buf[:0])
			for j := 0; j < 32; j++ {
				outSlice[j] ^= u[j]
			}
		}
	}

	copy(nodePriv[:], dk[:32])
	clampCurve25519(&nodePriv)

	copy(psk[:], dk[32:64])
	allZero := true
	for _, b := range psk {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		psk[0] = 1
	}

	np, err := curve25519.X25519(nodePriv[:], curve25519.Basepoint)
	if err != nil {
		return nodePriv, nodePub, discoPub, psk, err
	}
	copy(nodePub[:], np)

	dmac := hmac.New(sha256.New, nodePriv[:])
	dmac.Write([]byte(DiscoKeyLabel))
	var discoPriv [32]byte
	copy(discoPriv[:], dmac.Sum(nil))
	clampCurve25519(&discoPriv)

	dp, err := curve25519.X25519(discoPriv[:], curve25519.Basepoint)
	if err != nil {
		return nodePriv, nodePub, discoPub, psk, err
	}
	copy(discoPub[:], dp)
	return nodePriv, nodePub, discoPub, psk, nil
}

// EncodeInvite replicates esp32s3-idf/components/tailcat_esp/src/tc_cbor_invite.c tc_encode_invite()
// byte-for-byte to guarantee wire interoperability with official tailscale/tailcat.
func EncodeInvite(nodePub, discoPub, psk [32]byte, host string, derpPort, stunPort uint16, insecure bool) string {
	var b bytes.Buffer
	putHead := func(major uint8, val uint64) {
		base := major << 5
		switch {
		case val < 24:
			b.WriteByte(base | uint8(val))
		case val <= 0xFF:
			b.WriteByte(base | 24)
			b.WriteByte(uint8(val))
		case val <= 0xFFFF:
			b.WriteByte(base | 25)
			b.WriteByte(uint8(val >> 8))
			b.WriteByte(uint8(val & 0xFF))
		}
	}
	putTstr := func(s string) {
		putHead(3, uint64(len(s)))
		b.WriteString(s)
	}
	putBstr := func(data []byte) {
		putHead(2, uint64(len(data)))
		b.Write(data)
	}

	putHead(5, 4) // map(4): p, k, q, r
	putTstr("p")
	putBstr(nodePub[:])
	putTstr("k")
	putBstr(discoPub[:])
	putTstr("q")
	putBstr(psk[:])
	putTstr("r")
	putHead(4, 1) // array(1) regions
	putHead(5, 1) // map(1): N
	putTstr("N")
	putHead(4, 1) // array(1) nodes

	nodeFields := uint64(1)
	if derpPort != 0 && derpPort != DefaultDERPPort {
		nodeFields++
	}
	if stunPort != 0 && stunPort != DefaultSTUNPort {
		nodeFields++
	}
	if insecure {
		nodeFields++
	}
	putHead(5, nodeFields)
	putTstr("h")
	putTstr(host)
	if derpPort != 0 && derpPort != DefaultDERPPort {
		putTstr("d")
		putHead(0, uint64(derpPort))
	}
	if stunPort != 0 && stunPort != DefaultSTUNPort {
		putTstr("s")
		putHead(0, uint64(stunPort))
	}
	if insecure {
		putTstr("x")
		b.WriteByte(0xF5)
	}

	return "tc" + base64.RawURLEncoding.EncodeToString(b.Bytes())
}

// DeriveInvite derives the complete self-contained tc... Tailcat invite string from a
// short pairing passphrase and DERP server parameters.
func DeriveInvite(pairKey string, opts Options) (string, error) {
	host := strings.TrimSpace(opts.DERPHost)
	if host == "" {
		host = DefaultDERPHost
	}
	if strings.ContainsAny(host, " \t\r\n") {
		return "", errors.New("DERP 主机名不能包含空白字符")
	}
	derpPort := opts.DERPPort
	if derpPort == 0 {
		derpPort = DefaultDERPPort
	}
	_, nodePub, discoPub, psk, err := DeriveRawKeys(pairKey)
	if err != nil {
		return "", err
	}
	return EncodeInvite(nodePub, discoPub, psk, host, derpPort, opts.STUNPort, !opts.VerifyCert), nil
}
