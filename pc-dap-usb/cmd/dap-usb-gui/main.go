package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

//go:embed ui/*
var uiFS embed.FS

const (
	sessionCookieName        = "dap_usb_gui_session"
	sessionHeaderName        = "X-Session-Token"
	inviteUnreadableMessage  = "无法解密已保存的邀请码，原密文已保留。请重新输入或清除邀请码。"
	pairKeyUnreadableMessage = "无法解密已保存的短配对口令，原密文已保留。请重新输入或清除口令。"
)

type guiApp struct {
	hostAddr string
	token    string
	store    *ProfileStore
	runner   *BridgeRunner
	flash    *FlashService

	shutdownOnce sync.Once
	shutdownCh   chan struct{}

	uiClients  atomic.Int32
	closeGrace time.Duration
}

func newRandomToken() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}

func (a *guiApp) requestShutdown() {
	a.shutdownOnce.Do(func() {
		close(a.shutdownCh)
	})
}

// exitWhenWindowGone quits once no UI page has reconnected within the grace
// period (a reload reconnects well inside it). A running flash job finishes
// first so the target is never left half written.
func (a *guiApp) exitWhenWindowGone() {
	grace := a.closeGrace
	if grace <= 0 {
		grace = 3 * time.Second
	}
	for {
		select {
		case <-a.shutdownCh:
			return
		case <-time.After(grace):
		}
		if a.uiClients.Load() > 0 {
			return
		}
		if a.flash != nil && a.flash.isBusy() {
			continue
		}
		a.requestShutdown()
		return
	}
}

func (a *guiApp) validHost(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Host), a.hostAddr)
}

func (a *guiApp) validOrigin(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return u.Scheme == "http" && strings.EqualFold(u.Host, a.hostAddr)
}

func (a *guiApp) tokensEqual(got string) bool {
	return len(got) == len(a.token) && subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) == 1
}

func (a *guiApp) checkAuth(r *http.Request, allowCookieOnly bool) bool {
	if !a.validHost(r) || !a.validOrigin(r) {
		return false
	}
	if a.tokensEqual(r.Header.Get(sessionHeaderName)) {
		return true
	}
	if allowCookieOnly {
		if ck, err := r.Cookie(sessionCookieName); err == nil && a.tokensEqual(ck.Value) {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func decodeJSON(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	return dec.Decode(dst)
}

func (a *guiApp) handler() http.Handler {
	sub, err := fs.Sub(uiFS, "ui")
	if err != nil {
		panic(err)
	}
	indexHTML, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		panic(err)
	}
	staticFS := http.FileServer(http.FS(sub))

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if !a.validHost(r) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			qTok := r.URL.Query().Get("token")
			hasCookie := false
			if ck, cerr := r.Cookie(sessionCookieName); cerr == nil && a.tokensEqual(ck.Value) {
				hasCookie = true
			}
			if qTok != "" && a.tokensEqual(qTok) {
				http.SetCookie(w, &http.Cookie{
					Name:     sessionCookieName,
					Value:    a.token,
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteStrictMode,
				})
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			if !hasCookie {
				http.Error(w, "unauthorized session", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'; img-src 'self' data:;")
			// Inject session token strictly for same-origin authorized page into a meta tag.
			injected := strings.Replace(string(indexHTML), "__SESSION_TOKEN__", a.token, 1)
			_, _ = w.Write([]byte(injected))
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		staticFS.ServeHTTP(w, r)
	})

	requireAPI := func(fn http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !a.checkAuth(r, false) {
				writeErr(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			fn(w, r)
		}
	}

	mux.HandleFunc("/api/bootstrap", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var flashSnap any
		if a.flash != nil {
			flashSnap = a.flash.BootstrapSnapshot()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"presets":  BuiltinPresets(),
			"profiles": a.store.Snapshot(),
			"status":   a.runner.Status(),
			"logs":     a.runner.Logs(),
			"flash":    flashSnap,
		})
	}))

	mux.HandleFunc("/api/events", func(w http.ResponseWriter, r *http.Request) {
		if !a.checkAuth(r, true) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("Connection", "keep-alive")

		ch, st, _ := a.runner.Subscribe()
		defer a.runner.Unsubscribe(ch)
		a.uiClients.Add(1)
		defer a.uiClients.Add(-1)

		sendEv := func(ev SSEEvent) bool {
			data, err := json.Marshal(ev)
			if err != nil {
				return true
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return false
			}
			flusher.Flush()
			return true
		}

		if !sendEv(SSEEvent{Type: "status", Status: st}) {
			return
		}
		keepalive := time.NewTicker(15 * time.Second)
		defer keepalive.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-a.shutdownCh:
				return
			case ev := <-ch:
				if !sendEv(ev) {
					return
				}
			case <-keepalive.C:
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	})

	mux.HandleFunc("/api/preview", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var cfg BridgeConfig
		if err := decodeJSON(r, &cfg); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cfg.Normalize()
		if err := validatePairKey(cfg.PairKey); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := cfg.validateListen(); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"command": cfg.PreviewCommand(),
			"config":  cfg,
		})
	}))

	mux.HandleFunc("/api/bridge/start", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ProfileID string       `json:"profileId"`
			Config    BridgeConfig `json:"config"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p := a.store.profile(req.ProfileID)
		if strings.TrimSpace(req.Config.Invite) == "" {
			req.Config.Invite = p.Config.Invite
			req.Config.HasInvite = p.inviteUnreadable()
		}
		if normalizePairKey(req.Config.PairKey) == "" {
			req.Config.PairKey = p.Config.PairKey
			req.Config.HasPairKey = p.pairKeyUnreadable()
		}
		req.Config.Normalize()
		if req.Config.Mode == "tailcat" {
			if req.Config.AuthMode == "invite" && req.Config.Invite == "" && p.inviteUnreadable() {
				writeErr(w, http.StatusBadRequest, inviteUnreadableMessage)
				return
			}
			if req.Config.AuthMode == "pair_key" && req.Config.PairKey == "" && p.pairKeyUnreadable() {
				writeErr(w, http.StatusBadRequest, pairKeyUnreadableMessage)
				return
			}
		}
		if err := a.runner.Start(req.Config); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": a.runner.Status()})
	}))

	mux.HandleFunc("/api/bridge/stop", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := a.runner.Stop(); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": a.runner.Status()})
	}))

	mux.HandleFunc("/api/logs/clear", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		a.runner.ClearLogs()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/api/profiles/save", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID           string       `json:"id"`
			Name         string       `json:"name"`
			Config       BridgeConfig `json:"config"`
			ClearInvite  bool         `json:"clearInvite"`
			ClearPairKey bool         `json:"clearPairKey"`
			SetActive    bool         `json:"setActive"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		state, err := a.store.UpsertWithSecrets(req.ID, req.Name, req.Config, req.ClearInvite, req.ClearPairKey, req.SetActive)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profiles": state})
	}))

	mux.HandleFunc("/api/profiles/delete", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		state, err := a.store.Delete(req.ID)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profiles": state})
	}))

	mux.HandleFunc("/api/profiles/prefs", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ActiveID string `json:"activeId"`
			Theme    string `json:"theme"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		state, err := a.store.SetActiveAndTheme(req.ActiveID, req.Theme)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profiles": state})
	}))

	mux.HandleFunc("/api/profiles/reveal-invite", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p := a.store.profile(req.ID)
		if p.inviteUnreadable() {
			writeErr(w, http.StatusBadRequest, inviteUnreadableMessage)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hasInvite": p.Config.Invite != "", "invite": p.Config.Invite})
	}))

	mux.HandleFunc("/api/profiles/reveal-pair-key", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p := a.store.profile(req.ID)
		if p.pairKeyUnreadable() {
			writeErr(w, http.StatusBadRequest, pairKeyUnreadableMessage)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hasPairKey": p.Config.PairKey != "", "pairKey": p.Config.PairKey})
	}))

	mux.HandleFunc("/api/discover", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		probes, err := DiscoverLANProbes(ctx, 1400*time.Millisecond)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "probes": probes})
	}))

	mux.HandleFunc("/api/diag", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		usbipBin := r.URL.Query().Get("usbipBin")
		rep := RunDiagnostics(a.runner.Status().BinaryPath, usbipBin)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "diag": rep})
	}))

	mux.HandleFunc("/api/usbip/detach", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Port     string `json:"port"`
			AllLocal bool   `json:"allLocal"`
			USBIPBin string `json:"usbipBin"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.AllLocal {
			detached, err := DetachLocalUSBIP(req.USBIPBin)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "detached": detached})
			return
		}
		if err := DetachUSBIPPort(req.USBIPBin, req.Port); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "detached": []string{req.Port}})
	}))

	mux.HandleFunc("/api/tools/firewall", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := AddFirewallRuleElevated(a.runner.Status().BinaryPath); err != nil {
			writeErr(w, http.StatusBadRequest, "发起管理员权限失败（可能取消了 UAC）："+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/api/tools/update-driver", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if err := UpdateDriverElevated(a.runner.Status().BinaryPath); err != nil {
			writeErr(w, http.StatusBadRequest, "发起管理员权限失败（可能取消了 UAC）："+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/api/probe/drives", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "drives": ListProbeDrives()})
	}))

	mux.HandleFunc("/api/probe/invite", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		inv, err := ReadProbeInvite(r.URL.Query().Get("drive"))
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "invite": inv})
	}))

	mux.HandleFunc("/api/probe/wifi", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			cfg, err := ReadProbeWifiConfig(r.URL.Query().Get("drive"))
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "wifi": cfg})
		case http.MethodPost:
			var req struct {
				Drive string     `json:"drive"`
				Wifi  WifiConfig `json:"wifi"`
			}
			if err := decodeJSON(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := WriteProbeWifiConfig(req.Drive, req.Wifi); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			a.runner.AppendSystemLog("ok", fmt.Sprintf("[GUI] 已保存 %s\\wifi.txt（请按一次探针 RESET 键生效）", strings.ToUpper(strings.TrimRight(req.Drive, `\/`))))
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	}))

	mux.HandleFunc("/api/probe/led", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			cfg, err := ReadProbeLedConfig(r.URL.Query().Get("drive"))
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "led": cfg})
		case http.MethodPost:
			var req struct {
				Drive string    `json:"drive"`
				Led   LedConfig `json:"led"`
			}
			if err := decodeJSON(r, &req); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			if err := WriteProbeLedConfig(req.Drive, req.Led); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			a.runner.AppendSystemLog("ok", fmt.Sprintf("[GUI] 已保存 %s\\led.txt（请按一次探针 RESET 键生效）", strings.ToUpper(strings.TrimRight(req.Drive, `\/`))))
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	}))

	// Edge hands new app windows to an already running process of the same
	// profile, so the launched process exiting cannot tell that a window closed.
	mux.HandleFunc("/api/window-closed", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go a.exitWhenWindowGone()
	}))

	mux.HandleFunc("/api/shutdown", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		go a.requestShutdown()
	}))

	if a.flash != nil {
		registerFlashRoutes(mux, requireAPI, a.flash)
	}

	return mux
}

func findEdgeBinary() string {
	candidates := []string{
		`C:\Program Files (x86)\Microsoft\Edge\Application\msedge.exe`,
		`C:\Program Files\Microsoft\Edge\Application\msedge.exe`,
	}
	if local := os.Getenv("LOCALAPPDATA"); local != "" {
		candidates = append(candidates, filepath.Join(local, `Microsoft\Edge\Application\msedge.exe`))
	}
	for _, c := range candidates {
		if fileExists(c) {
			return c
		}
	}
	if p, err := exec.LookPath("msedge.exe"); err == nil {
		return p
	}
	return ""
}

func launchDesktopWindow(targetURL string) (*exec.Cmd, bool) {
	if runtime.GOOS != "windows" {
		return nil, false
	}
	if edge := findEdgeBinary(); edge != "" {
		profileDir := filepath.Join(os.TempDir(), "DAPLink-USB-EdgeApp")
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			profileDir = filepath.Join(local, "DAPLink-USB", "edge-app-profile")
		}
		_ = os.MkdirAll(profileDir, 0o700)
		args := []string{
			"--app=" + targetURL,
			"--user-data-dir=" + profileDir,
			"--window-size=1220,820",
			"--no-first-run",
			"--no-default-browser-check",
			"--disable-features=msEdgeSidebarV2",
		}
		cmd := exec.Command(edge, args...)
		if err := cmd.Start(); err == nil {
			return cmd, true
		}
	}
	// Fallback: open in user's default browser.
	fallback := exec.Command("rundll32", "url.dll,FileProtocolHandler", targetURL)
	configureHiddenSysProcAttr(fallback)
	_ = fallback.Start()
	return nil, false
}

func main() {
	var (
		flagListen     = flag.String("listen", "127.0.0.1:0", "Local loopback bind address for GUI server")
		flagNoBrowser  = flag.Bool("no-browser", false, "Do not launch Edge app window automatically")
		flagBridgeBin  = flag.String("bridge-bin", "", "Path to dap-usb.exe (defaults to sibling dap-usb.exe)")
		flagConfigPath = flag.String("config", "", "Path to profiles.json")
	)
	flag.Parse()

	// Enforce loopback-only binding for safety.
	host, _, err := net.SplitHostPort(*flagListen)
	if err != nil || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
		fmt.Fprintln(os.Stderr, "dap-usb-gui only supports loopback listen addresses (e.g. 127.0.0.1:0)")
		os.Exit(2)
	}

	ln, err := net.Listen("tcp", *flagListen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen %s failed: %v\n", *flagListen, err)
		os.Exit(1)
	}
	defer ln.Close()

	store, err := NewProfileStore(*flagConfigPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load profile store failed: %v\n", err)
		os.Exit(1)
	}

	bin := strings.TrimSpace(*flagBridgeBin)
	if bin == "" {
		bin = FindSiblingBridgeBinary()
	}

	runner := NewBridgeRunner(bin)
	flashSvc, err := NewFlashService(store, runner, "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "init flash service failed: %v\n", err)
		os.Exit(1)
	}

	app := &guiApp{
		hostAddr:   ln.Addr().String(),
		token:      newRandomToken(),
		store:      store,
		runner:     runner,
		flash:      flashSvc,
		shutdownCh: make(chan struct{}),
	}

	srv := &http.Server{
		Handler:           app.handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		_ = srv.Serve(ln)
	}()

	launchURL := fmt.Sprintf("http://%s/?token=%s", app.hostAddr, app.token)
	if *flagNoBrowser {
		fmt.Printf("DAP_USB_GUI_URL=%s\n", launchURL)
	} else {
		if edgeCmd, dedicated := launchDesktopWindow(launchURL); dedicated && edgeCmd != nil {
			go func() {
				started := time.Now()
				_ = edgeCmd.Wait()
				// An immediate exit means Edge handed the window to a running process;
				// the page then reports its own close.
				if time.Since(started) > 2*time.Second {
					app.exitWhenWindowGone()
				}
			}()
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case <-sigCh:
	case <-app.shutdownCh:
	}

	_ = app.runner.Stop()
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = srv.Shutdown(shutCtx)
	cancel()
}
