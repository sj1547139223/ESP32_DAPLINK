package pairkey

import (
	"strings"
	"testing"
)

func TestPairKeyFirmwareByteLimit(t *testing.T) {
	for _, key := range []string{strings.Repeat("a", 128), strings.Repeat("测", 43)} {
		if _, err := DeriveInvite(key, DefaultOptions()); err == nil {
			t.Errorf("accepted %d bytes", len(key))
		}
	}
	if _, err := DeriveInvite(" "+strings.Repeat("测", 42)+"a ", DefaultOptions()); err != nil {
		t.Fatal(err)
	}
}

func TestDeriveInviteDeterministicAndValidation(t *testing.T) {
	if _, err := DeriveInvite("12345", DefaultOptions()); err == nil {
		t.Fatalf("expected error for short pair_key < 6 chars")
	}

	inv1, err := DeriveInvite("  dap-lab01-8899  ", DefaultOptions())
	if err != nil {
		t.Fatalf("DeriveInvite failed: %v", err)
	}
	inv2, err := DeriveInvite("dap-lab01-8899", DefaultOptions())
	if err != nil {
		t.Fatalf("DeriveInvite 2 failed: %v", err)
	}
	if inv1 != inv2 || !strings.HasPrefix(inv1, "tc") || len(inv1) < 100 {
		t.Fatalf("unexpected derived invite mismatch: %q vs %q", inv1, inv2)
	}

	invOtherKey, err := DeriveInvite("dap-lab01-8890", DefaultOptions())
	if err != nil || invOtherKey == inv1 {
		t.Fatalf("distinct pair_key must produce distinct invite")
	}

	invCustomDerp, err := DeriveInvite("dap-lab01-8899", Options{
		DERPHost:   "47.103.38.218",
		DERPPort:   14443,
		STUNPort:   13478,
		VerifyCert: false,
	})
	if err != nil || invCustomDerp == inv1 {
		t.Fatalf("custom DERP options must produce distinct invite: err=%v", err)
	}
}
