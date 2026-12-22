package transport

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/pairkey"
	"github.com/tailscale/tailcat"
)

// encodeESP32Invite replicates esp32s3-idf/components/tailcat_esp/src/tc_cbor_invite.c
// byte-for-byte to guarantee wire interoperability with official tailscale/tailcat.
func encodeESP32Invite(nodePub, discoPub, psk [32]byte, host string, derpPort, stunPort uint16, insecure bool) string {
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
	if derpPort != 0 && derpPort != 443 {
		nodeFields++
	}
	if stunPort != 0 && stunPort != 3478 {
		nodeFields++
	}
	if insecure {
		nodeFields++
	}
	putHead(5, nodeFields)
	putTstr("h")
	putTstr(host)
	if derpPort != 0 && derpPort != 443 {
		putTstr("d")
		putHead(0, uint64(derpPort))
	}
	if stunPort != 0 && stunPort != 3478 {
		putTstr("s")
		putHead(0, uint64(stunPort))
	}
	if insecure {
		putTstr("x")
		b.WriteByte(0xF5)
	}

	return "tc" + base64.RawURLEncoding.EncodeToString(b.Bytes())
}

func TestESP32InviteCompatibleWithOfficialTailcat(t *testing.T) {
	var nodePub, discoPub, psk [32]byte
	for i := range 32 {
		nodePub[i] = byte(i + 1)
		discoPub[i] = byte(i + 33)
		psk[i] = byte(i + 65)
	}

	// Default public Tailcat DERP (tc304a.ipn.dev:443)
	invite := encodeESP32Invite(nodePub, discoPub, psk, "tc304a.ipn.dev", 443, 3478, false)
	ci, err := tailcat.ParseAddr(tailcat.Addr(invite))
	if err != nil {
		t.Fatalf("official tailcat.ParseAddr rejected ESP32 invite: %v", err)
	}
	if ci.ServerPublic.Raw32() != nodePub {
		t.Fatalf("ServerPublic mismatch")
	}
	if ci.ServerDiscoPublic.Raw32() != discoPub {
		t.Fatalf("ServerDiscoPublic mismatch")
	}
	if [32]byte(ci.PresharedKey) != psk {
		t.Fatalf("PresharedKey mismatch")
	}
	if len(ci.Region) != 1 || len(ci.Region[0].Nodes) != 1 {
		t.Fatalf("unexpected region/nodes: %+v", ci.Region)
	}
	node := ci.Region[0].Nodes[0]
	if node.HostName != "tc304a.ipn.dev" || node.InsecureForTests {
		t.Fatalf("unexpected DERP node: %+v", node)
	}

	// Custom self-signed local test DERP (custom port + insecure flag)
	localInvite := encodeESP32Invite(nodePub, discoPub, psk, "127.0.0.1", 8443, 3479, true)
	ci2, err := tailcat.ParseAddr(tailcat.Addr(localInvite))
	if err != nil {
		t.Fatalf("ParseAddr rejected custom DERP invite: %v", err)
	}
	n2 := ci2.Region[0].Nodes[0]
	if n2.HostName != "127.0.0.1" || n2.DERPPort != 8443 || n2.STUNPort != 3479 || !n2.InsecureForTests {
		t.Fatalf("unexpected custom DERP node: %+v", n2)
	}

	// Verify pairkey.DeriveInvite produces a valid official tailcat.Addr for both default and custom DERP.
	pkDefault, err := pairkey.DeriveInvite("dap-remote-998877", pairkey.DefaultOptions())
	if err != nil {
		t.Fatalf("DeriveInvite default: %v", err)
	}
	ci3, err := tailcat.ParseAddr(tailcat.Addr(pkDefault))
	if err != nil || ci3.PresharedKey.IsZero() || ci3.Region[0].Nodes[0].HostName != "tc304a.ipn.dev" {
		t.Fatalf("ParseAddr rejected pairkey default invite: err=%v ci=%+v", err, ci3)
	}

	pkCustom, err := pairkey.DeriveInvite("dap-remote-998877", pairkey.Options{
		DERPHost:   "47.103.38.218",
		DERPPort:   14443,
		STUNPort:   13478,
		VerifyCert: false,
	})
	if err != nil {
		t.Fatalf("DeriveInvite custom: %v", err)
	}
	ci4, err := tailcat.ParseAddr(tailcat.Addr(pkCustom))
	if err != nil {
		t.Fatalf("ParseAddr rejected pairkey custom invite: %v", err)
	}
	n4 := ci4.Region[0].Nodes[0]
	if n4.HostName != "47.103.38.218" || n4.DERPPort != 14443 || n4.STUNPort != 13478 || !n4.InsecureForTests {
		t.Fatalf("unexpected pairkey custom DERP node: %+v", n4)
	}
}
