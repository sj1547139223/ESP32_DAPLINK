package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestBridgeConfigBuildArgsAndHIDLock(t *testing.T) {
	cfg := BridgeConfig{
		Mode:              "tailcat",
		Invite:            "tc1234567890abcdefghijklmnop",
		AllowRelay:        true,
		GatewayPortmap:    true,
		Port:              3245,
		Listen:            "127.0.0.1:4240",
		USBMode:           "winusb",
		PacketSize:        1088,
		PacketCount:       16,
		WithCDC:           false,
		Attach:            false,
		USBIPBin:          `C:\Program Files\USBip\usbip.exe`,
		AutoInstallDriver: false,
		Verbose:           true,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	args := cfg.BuildArgs()
	for _, want := range []string{
		"-tailcat", "-gateway-portmap=true", "-allow-relay=true",
		"-port", "3245", "-listen", "127.0.0.1:4240",
		"-usb-mode", "winusb", "-packet-size", "1088", "-packet-count", "16",
		"-with-cdc=false", "-attach=false", "-auto-install-driver=false",
		"-usbip-bin", `C:\Program Files\USBip\usbip.exe`, "-v",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing arg %q in %v", want, args)
		}
	}
	cfgStrict := cfg
	cfgStrict.AllowRelay = false
	cfgStrict.GatewayPortmap = false
	strictArgs := cfgStrict.BuildArgs()
	if !slices.Contains(strictArgs, "-allow-relay=false") || !slices.Contains(strictArgs, "-gateway-portmap=false") {
		t.Fatalf("explicit false flags missing in %v", strictArgs)
	}
	// Invite secret MUST NEVER appear in CLI argv or preview command.
	joined := strings.Join(args, " ")
	if strings.Contains(joined, cfg.Invite) || strings.Contains(cfg.PreviewCommand(), cfg.Invite) {
		t.Fatalf("invite token leaked into argv/preview")
	}

	// HID mode locks packet size to 64 and packet count to 1.
	hid := DefaultBridgeConfig()
	hid.Mode = "lan"
	hid.LANHost = "192.168.1.50"
	hid.USBMode = "hid"
	hid.PacketSize = 1088
	hid.PacketCount = 16
	hid.Normalize()
	if hid.PacketSize != 64 || hid.PacketCount != 1 {
		t.Fatalf("HID not locked: size=%d count=%d", hid.PacketSize, hid.PacketCount)
	}
	hargs := hid.BuildArgs()
	if !slices.Contains(hargs, "-lan") || !slices.Contains(hargs, "192.168.1.50") {
		t.Fatalf("bad lan args: %v", hargs)
	}

	// Clamp out-of-range WinUSB bounds.
	oob := DefaultBridgeConfig()
	oob.Mode = "discover"
	oob.PacketSize = 9999
	oob.PacketCount = 99
	oob.Normalize()
	if oob.PacketSize != 1088 || oob.PacketCount != 16 {
		t.Fatalf("bounds not clamped: size=%d count=%d", oob.PacketSize, oob.PacketCount)
	}
}

func TestProfileStoreDPAPIAndNoPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	store, err := NewProfileStore(path)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}

	secret := "tc_super_secret_invite_token_9876543210"
	cfg := DefaultBridgeConfig()
	cfg.Invite = secret
	cfg.PacketSize = 1088
	cfg.PacketCount = 16
	snap, err := store.Upsert("p1", "测试方案", cfg, false, true)
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	for _, p := range snap.Profiles {
		if p.Config.Invite != "" {
			t.Fatalf("Snapshot exposed plaintext invite")
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("profiles.json contains plaintext invite token!")
	}
	if !bytes.Contains(raw, []byte(dpapiPrefix)) {
		t.Fatalf("profiles.json missing encrypted prefix %q", dpapiPrefix)
	}

	// Reload from disk and verify roundtrip decryption + preserving secret on blank update.
	store2, err := NewProfileStore(path)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if got := store2.ResolveInvite("p1", ""); got != secret {
		t.Fatalf("roundtrip invite mismatch: got len=%d want len=%d", len(got), len(secret))
	}
	cfgUpdate := cfg
	cfgUpdate.Invite = ""
	cfgUpdate.PacketSize = 512
	if _, err := store2.Upsert("p1", "测试方案", cfgUpdate, false, true); err != nil {
		t.Fatalf("Upsert preserve secret: %v", err)
	}
	if got := store2.ResolveInvite("p1", ""); got != secret {
		t.Fatalf("blank update wiped existing secret")
	}
	if _, err := store2.Upsert("p1", "测试方案", cfgUpdate, true, true); err != nil {
		t.Fatalf("Upsert clear secret: %v", err)
	}
	if got := store2.ResolveInvite("p1", ""); got != "" {
		t.Fatalf("clearInvite did not clear secret")
	}
}

func TestRunnerRedactionAndStatusParsing(t *testing.T) {
	r := NewBridgeRunner("")
	secret := "tcExactSecretValueForUnitTest0123456789"
	r.activeInvite = secret
	r.status.Running = true

	r.ingestRawLine("Paste ESP32 Tailcat invite (tc...): 12:00:00 waiting up to 60s for two consecutive direct UDP probes before offering USB/IP...")
	r.ingestRawLine("12:00:01 using token " + secret + " and tcAnotherVeryLongToken_0123456789ABCDEF")
	r.ingestRawLine("12:00:02 portmapper: successfully obtained mapping: 116.237.150.6:55831")
	r.ingestRawLine("12:00:03 tailcat path: P2P UDP direct (101.90.17.128:37400) RTT=25ms")
	r.ingestRawLine("12:00:04 USB/IP server listening on 127.0.0.1:3240 (CMSIS-DAP (winusb, 1088B) + Virtual CDC Serial)")
	r.ingestRawLine("12:00:05 probe connected: ESP32S3 CMSIS-DAP (pkt=1088B, pipeline=16, uart=true)")
	r.ingestRawLine("12:00:06 usbip: virtual winusb device attached (busid=1-1, with_cdc=true)")

	st := r.Status()
	if st.State != "attached" || !st.ProbeConnected || st.PathMode != "direct" || st.PathEndpoint != "101.90.17.128:37400" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.NegotiatedSize != 1088 || st.NegotiatedCnt != 16 || !st.WithCDC {
		t.Fatalf("unexpected caps: size=%d cnt=%d cdc=%v", st.NegotiatedSize, st.NegotiatedCnt, st.WithCDC)
	}
	if st.LastRTTMS == nil || *st.LastRTTMS != 25 || len(st.RTTHistory) != 1 {
		t.Fatalf("unexpected rtt: %v hist=%d", st.LastRTTMS, len(st.RTTHistory))
	}

	// Simulate wireless drop while virtual USB stays attached, followed by background reconnect.
	r.ingestRawLine("12:00:07 probe connection lost, reconnecting in background...")
	stLost := r.Status()
	if stLost.State != "attached" || stLost.ProbeConnected || stLost.PathMode != "reconnecting" {
		t.Fatalf("expected attached+reconnecting status, got: %+v", stLost)
	}
	r.ingestRawLine("12:00:08 tailcat path: DERP relay (derp#901) RTT=38ms")
	r.ingestRawLine("12:00:09 probe connected: ESP32S3 CMSIS-DAP (pkt=1088B, pipeline=16, uart=true)")
	stRec := r.Status()
	if !stRec.ProbeConnected || stRec.PathMode != "relay" {
		t.Fatalf("expected recovered probe status, got: %+v", stRec)
	}
	for _, entry := range r.Logs() {
		if strings.Contains(entry.Text, secret) || strings.Contains(entry.Text, "tcAnotherVeryLongToken") {
			t.Fatalf("log line leaked invite token: %s", entry.Text)
		}
	}
}

func TestWifiTextRoundtripPreservesPasswordAndComments(t *testing.T) {
	orig := "# keep comment\nssid=MyAP\npass=OldSecret123\ncustom_key=abc\nderp_host=47.103.38.218\nderp_port=14443\nstun_port=13478\nverify_cert=0\nportmap=lease\n"
	parsed, oldPass := parseWifiText(orig)
	if parsed.SSID != "MyAP" || !parsed.HasPass || oldPass != "OldSecret123" || parsed.DerpPort != 14443 || parsed.VerifyCert || parsed.Portmap != "lease" {
		t.Fatalf("unexpected parsed wifi: %+v", parsed)
	}
	parsed.SSID = "NewAP"
	parsed.Pass = ""
	parsed.KeepExistingPass = true
	rendered, err := renderWifiText(parsed, orig)
	if err != nil {
		t.Fatalf("renderWifiText: %v", err)
	}
	for _, want := range []string{"ssid=NewAP\n", "pass=OldSecret123\n", "verify_cert=0\n", "portmap=lease\n", "# keep comment\n", "custom_key=abc\n"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("missing %q in rendered:\n%s", want, rendered)
		}
	}
}

func TestParseUSBIPPorts(t *testing.T) {
	sample := "Imported USB devices\n====================\nPort 00: <Port in Use> at High Speed(480Mbps)\n       ARM : DAPLink (0d28:0204)\n       1-1 -> usbip://127.0.0.1:3240/1-1\nPort 01: <Port in Use> at Full Speed(12Mbps)\n       usbip://192.168.1.8:3240/1-2\n"
	ports := parseUSBIPPorts(sample)
	if len(ports) != 2 || ports[0].Port != "00" || !ports[0].Local || ports[1].Port != "01" || ports[1].Local {
		t.Fatalf("unexpected ports: %+v", ports)
	}
}

func TestHTTPAPIAuthAndHostChecks(t *testing.T) {
	store, err := NewProfileStore(filepath.Join(t.TempDir(), "profiles.json"))
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	app := &guiApp{
		hostAddr:   "127.0.0.1:45678",
		token:      newRandomToken(),
		store:      store,
		runner:     NewBridgeRunner(""),
		shutdownCh: make(chan struct{}),
	}
	h := app.handler()

	// Missing token -> 401
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:45678/api/bootstrap", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}

	// Bad Host header (DNS rebinding attempt) -> 401
	req = httptest.NewRequest(http.MethodGet, "http://evil.example/api/bootstrap", nil)
	req.Header.Set(sessionHeaderName, app.token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad Host, got %d", rec.Code)
	}

	// Cross-origin request -> 401
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:45678/api/bootstrap", nil)
	req.Header.Set(sessionHeaderName, app.token)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad Origin, got %d", rec.Code)
	}

	// Valid Host + Token -> 200 JSON
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:45678/api/bootstrap", nil)
	req.Header.Set(sessionHeaderName, app.token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid token, got %d: %s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil || payload["ok"] != true {
		t.Fatalf("bad bootstrap json: %s", rec.Body.String())
	}
}

func TestFirewallRegistryRuleMatcher(t *testing.T) {
	target := `H:\Trae\ESP32_DAPLINK\DAPLink-USB-Windows-x64\dap-usb.exe`
	goodUDP := `v2.30|Action=Allow|Active=TRUE|Dir=In|Protocol=17|App=h:\trae\ESP32_DAPLINK\DAPLink-USB-Windows-x64\dap-usb.exe|Name=DAPLink dap-usb UDP|`
	if ok, name := matchWindowsFirewallRuleValue(goodUDP, target); !ok || name != "DAPLink dap-usb UDP" {
		t.Fatalf("expected UDP rule match, got ok=%v name=%q", ok, name)
	}
	goodAny := `v2.30|Action=Allow|Active=TRUE|Dir=In|App=H:\Trae\ESP32_DAPLINK\DAPLink-USB-Windows-x64\dap-usb.exe|Name=@FirewallAPI.dll,-123|`
	if ok, name := matchWindowsFirewallRuleValue(goodAny, target); !ok || name != "DAPLink dap-usb UDP" {
		t.Fatalf("expected Any-proto rule match, got ok=%v name=%q", ok, name)
	}
	for _, bad := range []string{
		`v2.30|Action=Allow|Active=FALSE|Dir=In|Protocol=17|App=` + target + `|Name=Disabled|`,
		`v2.30|Action=Block|Active=TRUE|Dir=In|Protocol=17|App=` + target + `|Name=Blocked|`,
		`v2.30|Action=Allow|Active=TRUE|Dir=Out|Protocol=17|App=` + target + `|Name=Outbound|`,
		`v2.30|Action=Allow|Active=TRUE|Dir=In|Protocol=6|App=` + target + `|Name=TCPOnly|`,
		`v2.30|Action=Allow|Active=TRUE|Dir=In|Protocol=17|App=C:\Other\dap-usb.exe|Name=OtherPath|`,
	} {
		if ok, _ := matchWindowsFirewallRuleValue(bad, target); ok {
			t.Fatalf("unexpected match for rule: %s", bad)
		}
	}
}

func TestWindowsDefaultRoutes(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows route query")
	}
	routes := listWindowsDefaultRoutes()
	for i := 1; i < len(routes); i++ {
		prev, cur := routes[i-1], routes[i]
		if prev.RouteMetric+prev.InterfaceMetric > cur.RouteMetric+cur.InterfaceMetric {
			t.Fatalf("default routes out of metric order: %+v", routes)
		}
	}
}

func TestPairKeyDPAPIStorageAndDerivation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	store, err := NewProfileStore(path)
	if err != nil {
		t.Fatalf("NewProfileStore: %v", err)
	}

	pkSecret := "dap-remote-board-889922"
	cfg := DefaultBridgeConfig()
	cfg.AuthMode = "pair_key"
	cfg.PairKey = pkSecret
	cfg.PairDerpHost = "47.103.38.218"
	cfg.PairDerpPort = 14443
	cfg.PairStunPort = 13478
	cfg.PairInsecure = true

	inv, err := cfg.EffectiveInvite()
	if err != nil || !strings.HasPrefix(inv, "tc") {
		t.Fatalf("EffectiveInvite failed: inv=%q err=%v", inv, err)
	}
	if strings.Contains(cfg.PreviewCommand(), pkSecret) {
		t.Fatalf("PreviewCommand leaked pair_key")
	}

	snap, err := store.UpsertWithSecrets("remote1", "异地探针", cfg, false, false, true)
	if err != nil {
		t.Fatalf("UpsertWithSecrets: %v", err)
	}
	for _, p := range snap.Profiles {
		if p.Config.PairKey != "" {
			t.Fatalf("Snapshot exposed plaintext pair_key")
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if bytes.Contains(raw, []byte(pkSecret)) {
		t.Fatalf("profiles.json leaked plaintext pair_key")
	}

	store2, err := NewProfileStore(path)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	if got := store2.ResolvePairKey("remote1", ""); got != pkSecret {
		t.Fatalf("roundtrip pair_key mismatch: got=%q want=%q", got, pkSecret)
	}

	// Verify wifi.txt pair_key roundtrip & preservation
	wifiOrig := "ssid=OfficeWiFi\npass=SecretPass\npair_key=" + pkSecret + "\nportmap=lease\n"
	wParsed, _ := parseWifiText(wifiOrig)
	if !wParsed.HasPairKey {
		t.Fatalf("expected HasPairKey=true")
	}
	wParsed.SSID = "RemoteSiteWiFi"
	wParsed.KeepExistingPass = true
	wParsed.KeepExistingPairKey = true
	rendered, err := renderWifiText(wParsed, wifiOrig)
	if err != nil || !strings.Contains(rendered, "pair_key="+pkSecret+"\n") {
		t.Fatalf("wifi.txt did not preserve pair_key: err=%v rendered=\n%s", err, rendered)
	}

	// Verify standalone led.txt parsing, rendering, and legacy relay=/led_* stripping from wifi.txt
	wifiLegacy := "ssid=OfficeWiFi\npass=SecretPass\nrelay=ws://legacy.invalid\nled_ready=#00ff99\n"
	wClean, _ := parseWifiText(wifiLegacy)
	wClean.KeepExistingPass = true
	renderedClean, err := renderWifiText(wClean, wifiLegacy)
	if err != nil {
		t.Fatalf("renderWifiText clean: %v", err)
	}
	if strings.Contains(renderedClean, "relay=") || strings.Contains(renderedClean, "led_ready=") {
		t.Fatalf("wifi.txt should strip legacy relay= and old led_* keys, got:\n%s", renderedClean)
	}

	ledSample := "# custom led\nbrightness=0\nready=#00ff99\nled_debug=ff00cc\n"
	lParsed := parseLedText(ledSample)
	if lParsed.Brightness == nil || *lParsed.Brightness != 0 || lParsed.Ready != "#00FF99" || lParsed.Debug != "#FF00CC" || lParsed.USB != defaultLedUSB {
		t.Fatalf("unexpected parsed led.txt: %+v", lParsed)
	}
	renderedLed, err := renderLedText(lParsed, ledSample)
	if err != nil {
		t.Fatalf("renderLedText: %v", err)
	}
	for _, want := range []string{"brightness=0\r\n", "ready=#00FF99\r\n", "debug=#FF00CC\r\n", "usb=#2266FF\r\n"} {
		if !strings.Contains(renderedLed, want) {
			t.Fatalf("missing %q in rendered led.txt:\n%s", want, renderedLed)
		}
	}
}
