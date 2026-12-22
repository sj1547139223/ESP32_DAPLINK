package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestUnreadableSecretsSurviveUntilReplacedOrCleared(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	raw := `{"activeId":"p","profiles":[{"id":"p","name":"P","config":{"authMode":"pair_key"},"inviteEnc":"dpapi:!invite","pairKeyEnc":"dpapi:!pair"}]}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := NewProfileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := store.SetActiveAndTheme("", "light")
	if err != nil {
		t.Fatal(err)
	}
	p := snap.Profiles[0]
	if !p.HasInvite || !p.HasPairKey || !p.InviteUnreadable || !p.PairKeyUnreadable {
		t.Fatal("missing unreadable credential warning")
	}
	public, err := json.Marshal(snap)
	if err != nil || bytes.Contains(public, []byte("dpapi:")) {
		t.Fatal("snapshot contains ciphertext or failed to serialize")
	}
	if _, err = store.Upsert("p", "renamed", p.Config, false, true); err != nil {
		t.Fatal(err)
	}
	var disk ProfileFile
	if err = json.Unmarshal(readTestFile(t, path), &disk); err != nil {
		t.Fatal(err)
	}
	if disk.Profiles[0].InviteEnc != "dpapi:!invite" || disk.Profiles[0].PairKeyEnc != "dpapi:!pair" {
		t.Fatal("editing unrelated fields changed ciphertext")
	}
	app := &guiApp{hostAddr: "127.0.0.1:45200", token: newRandomToken(), store: store, runner: NewBridgeRunner(filepath.Join(t.TempDir(), "missing.exe"))}
	h := app.handler()
	for _, route := range []string{"/api/profiles/reveal-invite", "/api/profiles/reveal-pair-key", "/api/bridge/start"} {
		req := httptest.NewRequest(http.MethodPost, "http://"+app.hostAddr+route, strings.NewReader(`{"id":"p","profileId":"p","config":{"mode":"tailcat","authMode":"pair_key"}}`))
		req.Header.Set(sessionHeaderName, app.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "无法解密") || strings.Contains(rec.Body.String(), "dpapi:") {
			t.Fatalf("%s should report only the credential problem", route)
		}
	}
	p.Config.PairKey = "new-pairing-value"
	snap, err = store.UpsertWithSecrets("p", "P", p.Config, true, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if p := snap.Profiles[0]; p.HasInvite || p.InviteUnreadable || !p.HasPairKey || p.PairKeyUnreadable {
		t.Fatal("explicit clear or replacement failed")
	}
	reloaded, err := NewProfileStore(path)
	if err != nil || reloaded.ResolvePairKey("p", "") != p.Config.PairKey || reloaded.profile("p").InviteEnc != "" {
		t.Fatal("replacement did not survive a reload")
	}
	p.Config.Invite = "tcReplacementInvite12345"
	p.Config.PairKey = ""
	if _, err := store.UpsertWithSecrets("p", "P", p.Config, true, true, true); err != nil {
		t.Fatal(err)
	}
	if store.ResolveInvite("p", "") != p.Config.Invite || store.profile("p").PairKeyEnc != "" {
		t.Fatal("a stale clear flag discarded new input")
	}
}

func TestProfileWriteFailureDoesNotPublishChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	store, err := NewProfileStore(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := DefaultBridgeConfig()
	cfg.PairKey = "original"
	before, err := store.Upsert("second", "Second", cfg, false, true)
	if err != nil {
		t.Fatal(err)
	}
	original := readTestFile(t, path)
	if err = os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	cfg.PairKey = "replacement"
	for name, change := range map[string]func() (PublicProfileState, error){
		"delete":      func() (PublicProfileState, error) { return store.Delete("second") },
		"create":      func() (PublicProfileState, error) { return store.Upsert("third", "Third", cfg, false, true) },
		"edit":        func() (PublicProfileState, error) { return store.Upsert("second", "Edited", cfg, false, true) },
		"preferences": func() (PublicProfileState, error) { return store.SetActiveAndTheme("default", "light") },
	} {
		if _, err := change(); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
		if !reflect.DeepEqual(store.Snapshot(), before) || store.ResolvePairKey("second", "") != "original" || !bytes.Equal(readTestFile(t, path), original) {
			t.Fatalf("%s changed the store or disk after a failed save", name)
		}
	}
	if err = os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if _, err = store.SetActiveAndTheme("", "light"); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewProfileStore(path)
	before.Theme = "light"
	if err != nil || !reflect.DeepEqual(reloaded.Snapshot(), before) || reloaded.ResolvePairKey("second", "") != "original" {
		t.Fatal("a subsequent save persisted failed changes")
	}
}

func TestWifiIndentedKeysAndReadFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wifi.txt")
	cfg := DefaultWifiConfig()
	cfg.SSID = "new"
	if err := writeWifiFile(path, cfg); err != nil {
		t.Fatal(err)
	}
	orig := "\ufeff  ssid=old\r\n\tssid= final \r\n \tpass= a=b \r\n\tpair_key=  abcdef  \r\n  derp_port=14443\r\n\tverify_cert=0\r\n  # note\r\n  extra= x \r\n"
	if err := os.WriteFile(path, []byte(orig), 0600); err != nil {
		t.Fatal(err)
	}
	parsed, pass, key := parseWifiTextFull(orig)
	if parsed.SSID != " final " || pass != " a=b " || key != "abcdef" || parsed.DerpPort != 14443 || parsed.VerifyCert {
		t.Fatal("firmware indentation, value or ordering mismatch")
	}
	cfg.KeepExistingPass, cfg.KeepExistingPairKey = true, true
	if err := writeWifiFile(path, cfg); err != nil {
		t.Fatal(err)
	}
	out := string(readTestFile(t, path))
	for _, want := range []string{"ssid=new\n", "pass= a=b \n", "pair_key=abcdef\n", "  # note\n", "  extra= x \n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, key := range []string{"ssid=", "pass=", "pair_key=", "verify_cert="} {
		if strings.Count(out, key) != 1 {
			t.Errorf("expected exactly one %s", key)
		}
	}
	if strings.Contains(out, "derp_port=") {
		t.Error("stale DERP override")
	}
	if err := writeWifiFile(t.TempDir(), cfg); err == nil || !strings.Contains(err.Error(), "读取原 wifi.txt") {
		t.Fatalf("expected abort at read, got %v", err)
	}
}

func TestPairKeyByteLimits(t *testing.T) {
	store, err := NewProfileStore(filepath.Join(t.TempDir(), "profiles.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		key   string
		valid bool
	}{
		{"你好", true}, {"12345", false}, {"\t" + strings.Repeat("界", 42) + "X  ", true},
		{strings.Repeat("界", 42) + "XY", false}, {strings.Repeat("a", 128), false},
		{strings.Repeat("a", 125) + "\u3000", false}, {"123\n456", false},
	} {
		cfg := DefaultBridgeConfig()
		cfg.PairKey = tc.key
		if err := cfg.Validate(); (err == nil) != tc.valid {
			t.Errorf("bridge validation for %d bytes: %v", len(tc.key), err)
		}
		if _, err := store.Upsert("p", "P", cfg, false, true); (err == nil) != tc.valid {
			t.Errorf("profile validation for %d bytes: %v", len(tc.key), err)
		}
		wifi := DefaultWifiConfig()
		wifi.SSID, wifi.PairKey = "ap", tc.key
		if _, err := renderWifiText(wifi, ""); (err == nil) != tc.valid {
			t.Errorf("wifi validation for %d bytes: %v", len(tc.key), err)
		}
	}
	wifi := WifiConfig{SSID: "ap", KeepExistingPairKey: true}
	if _, err := renderWifiText(wifi, "\tpair_key="+strings.Repeat("界", 43)); err == nil {
		t.Error("accepted overlong saved Wi-Fi key")
	}
}

func TestAttachPortAndLANHandshake(t *testing.T) {
	cfg := DefaultBridgeConfig()
	cfg.Mode = "discover"
	cfg.Port = 3241
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Listen = "127.0.0.1:3241"
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "3240") {
		t.Fatalf("invalid auto-attach combination: %v", err)
	}
	cfg.Attach = false
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"lan", "discover"} {
		r := NewBridgeRunner("")
		r.status.Running, r.status.Mode = true, mode
		r.ingestRawLine("transport: LAN TCP direct -> 192.0.2.5:3240")
		r.ingestRawLine("usbip: virtual winusb device attached (busid=1-1, with_cdc=true)")
		if st := r.Status(); st.State != "attached" || st.ProbeConnected || st.PathMode == "lan" {
			t.Fatal("showed LAN ready before handshake")
		}
		r.ingestRawLine("probe connected: ESP32S3 CMSIS-DAP (pkt=512B, pipeline=8, uart=true)")
		if st := r.Status(); !st.ProbeConnected || st.PathMode != "lan" {
			t.Fatal("missing LAN status after handshake")
		}
		r.ingestRawLine("probe connection lost")
		r.ingestRawLine("transport: LAN TCP auto-discover -> 192.0.2.5:3240")
		if st := r.Status(); st.ProbeConnected || st.PathMode != "reconnecting" {
			t.Fatal("showed LAN ready before reconnect")
		}
	}
}
