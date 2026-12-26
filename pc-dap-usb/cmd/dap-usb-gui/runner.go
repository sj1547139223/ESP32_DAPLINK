package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxLogLines   = 1500
	maxRTTHistory = 48
)

var (
	tcTokenRe   = regexp.MustCompile(`\btc[A-Za-z0-9_-]{20,}\b`)
	pathLogRe   = regexp.MustCompile(`tailcat path:\s*(P2P UDP direct|DERP relay)\s*\(([^)]*)\)(?:\s*RTT=(\S+))?`)
	probeConnRe = regexp.MustCompile(`probe connected:\s*(.+?)\s*\(pkt=(\d+)B,\s*pipeline=(\d+),\s*uart=(true|false)\)`)
	lanDirectRe = regexp.MustCompile(`transport:\s*LAN TCP (?:direct|auto-discover)\s*->\s*(\S+)`)
	usbListenRe = regexp.MustCompile(`USB/IP server listening on\s+(\S+)\s+\((.+)\)`)
	usbAttachRe = regexp.MustCompile(`virtual\s+(\w+)\s+device attached\s*\(busid=([^,]+),\s*with_cdc=(true|false)\)`)
	portmapOKRe = regexp.MustCompile(`successfully obtained mapping:\s*([^\r\n]+)`)
	waitPathRe  = regexp.MustCompile(`waiting for direct UDP, probe reports\s+(.+)`)
	meowRTTRe   = regexp.MustCompile(`MEOW handshake succeeded in\s+(\S+)`)
)

type LogEntry struct {
	Seq   uint64 `json:"seq"`
	Time  string `json:"time"`
	Level string `json:"level"` // "info" | "ok" | "warn" | "err"
	Text  string `json:"text"`
}

type RTTSample struct {
	Time string  `json:"time"`
	MS   float64 `json:"ms"`
	Mode string  `json:"mode"` // "direct" | "relay"
}

type BridgeStatus struct {
	State          string      `json:"state"` // "idle" | "starting" | "waiting_direct" | "listening" | "attached" | "stopping" | "error"
	Running        bool        `json:"running"`
	PID            int         `json:"pid"`
	StartedAtUnix  int64       `json:"startedAtUnix"`
	Mode           string      `json:"mode"`
	ProbeConnected bool        `json:"probeConnected"`
	PathMode       string      `json:"pathMode"` // "" | "direct" | "relay" | "lan" | "waiting" | "reconnecting"
	PathEndpoint   string      `json:"pathEndpoint"`
	LastRTTMS      *float64    `json:"lastRttMs"`
	LastRTTText    string      `json:"lastRttText"`
	RTTHistory     []RTTSample `json:"rttHistory"`
	BoardName      string      `json:"boardName"`
	NegotiatedSize int         `json:"negotiatedSize"`
	NegotiatedCnt  int         `json:"negotiatedCount"`
	WithCDC        bool        `json:"withCDC"`
	USBMode        string      `json:"usbMode"`
	ListenAddr     string      `json:"listenAddr"`
	VirtualSerial  string      `json:"virtualSerial"`
	PortmapInfo    string      `json:"portmapInfo"`
	LastWaitInfo   string      `json:"lastWaitInfo"`
	LastError      string      `json:"lastError"`
	ExitCode       *int        `json:"exitCode"`
	CommandPreview string      `json:"commandPreview"`
	BinaryPath     string      `json:"binaryPath"`
}

type SSEEvent struct {
	Type   string `json:"type"` // "status" | "log" | "clear" | "flash_progress"
	Status any    `json:"status,omitempty"`
	Log    any    `json:"log,omitempty"`
	Flash  any    `json:"flash,omitempty"`
}

type BridgeRunner struct {
	mu            sync.Mutex
	cmd           *exec.Cmd
	stopping      bool
	activeInvite  string
	activePairKey string
	status        BridgeStatus
	logs          []LogEntry
	nextSeq       uint64
	subs          map[chan SSEEvent]struct{}
	doneCh        chan struct{}
}

func NewBridgeRunner(binPath string) *BridgeRunner {
	return &BridgeRunner{
		status: BridgeStatus{
			State:         "idle",
			VirtualSerial: "ESP32S3-NET-0001",
			BinaryPath:    binPath,
		},
		subs: make(map[chan SSEEvent]struct{}),
	}
}

func FindSiblingBridgeBinary() string {
	if exe, err := os.Executable(); err == nil {
		cand := filepath.Join(filepath.Dir(exe), "dap-usb.exe")
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	for _, cand := range []string{
		`.\dap-usb.exe`,
		`H:\Trae\ESP32_DAPLINK\DAPLink-USB-Windows-x64\dap-usb.exe`,
		`H:\Trae\ESP32_DAPLINK\pc-dap-usb\dap-usb.exe`,
	} {
		if abs, err := filepath.Abs(cand); err == nil {
			if st, err := os.Stat(abs); err == nil && !st.IsDir() {
				return abs
			}
		}
	}
	if p, err := exec.LookPath("dap-usb.exe"); err == nil {
		return p
	}
	return ""
}

func redactLine(line string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			line = strings.ReplaceAll(line, s, "<secret>")
		}
	}
	line = tcTokenRe.ReplaceAllString(line, "<invite>")
	return line
}

func parseDurationMS(s string) (float64, bool) {
	s = strings.TrimSpace(strings.TrimSuffix(s, ","))
	if d, err := time.ParseDuration(s); err == nil {
		return float64(d.Microseconds()) / 1000.0, true
	}
	if strings.HasSuffix(s, "ms") {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(s, "ms"), 64); err == nil {
			return v, true
		}
	}
	return 0, false
}

func classifyLogLevel(line string) string {
	low := strings.ToLower(line)
	switch {
	case strings.Contains(low, "fatal"), strings.Contains(low, "unavailable"),
		strings.Contains(low, "failed"), strings.Contains(low, "error"):
		return "err"
	case strings.Contains(low, "warning"), strings.Contains(low, "warn"),
		strings.Contains(low, "lost"), strings.Contains(low, "reconnect"),
		strings.Contains(low, "closed dap stream"), strings.Contains(low, "derp relay"):
		return "warn"
	case strings.Contains(low, "p2p udp direct"), strings.Contains(low, "device attached"),
		strings.Contains(low, "probe connected"), strings.Contains(low, "successfully obtained mapping"),
		strings.Contains(low, "handshake succeeded"):
		return "ok"
	default:
		return "info"
	}
}

func (r *BridgeRunner) Subscribe() (chan SSEEvent, BridgeStatus, []LogEntry) {
	ch := make(chan SSEEvent, 128)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	st := r.copyStatusLocked()
	logs := append([]LogEntry(nil), r.logs...)
	r.mu.Unlock()
	return ch, st, logs
}

func (r *BridgeRunner) Unsubscribe(ch chan SSEEvent) {
	r.mu.Lock()
	delete(r.subs, ch)
	r.mu.Unlock()
}

func (r *BridgeRunner) BroadcastEvent(ev SSEEvent) {
	r.mu.Lock()
	r.broadcastLocked(ev)
	r.mu.Unlock()
}

func (r *BridgeRunner) broadcastLocked(ev SSEEvent) {
	for ch := range r.subs {
		select {
		case ch <- ev:
		default:
			// Drop oldest queued event for slow browser tab.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- ev:
			default:
			}
		}
	}
}

func (r *BridgeRunner) copyStatusLocked() BridgeStatus {
	st := r.status
	if r.status.RTTHistory != nil {
		st.RTTHistory = append([]RTTSample(nil), r.status.RTTHistory...)
	}
	if r.status.LastRTTMS != nil {
		v := *r.status.LastRTTMS
		st.LastRTTMS = &v
	}
	if r.status.ExitCode != nil {
		v := *r.status.ExitCode
		st.ExitCode = &v
	}
	return st
}

func (r *BridgeRunner) Status() BridgeStatus {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.copyStatusLocked()
}

func (r *BridgeRunner) Logs() []LogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]LogEntry(nil), r.logs...)
}

func (r *BridgeRunner) ClearLogs() {
	r.mu.Lock()
	r.logs = nil
	r.broadcastLocked(SSEEvent{Type: "clear"})
	r.mu.Unlock()
}

func (r *BridgeRunner) appendLogLocked(level, text string) {
	r.nextSeq++
	entry := LogEntry{
		Seq:   r.nextSeq,
		Time:  time.Now().Format("15:04:05"),
		Level: level,
		Text:  text,
	}
	r.logs = append(r.logs, entry)
	if len(r.logs) > maxLogLines {
		r.logs = append([]LogEntry(nil), r.logs[len(r.logs)-maxLogLines:]...)
	}
	r.broadcastLocked(SSEEvent{Type: "log", Log: entry})
}

func (r *BridgeRunner) AppendSystemLog(level, text string) {
	r.mu.Lock()
	r.appendLogLocked(level, redactLine(text, r.activeInvite, r.activePairKey))
	r.mu.Unlock()
}

func (r *BridgeRunner) Start(cfg BridgeConfig) error {
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	effectiveInvite, err := cfg.EffectiveInvite()
	if err != nil {
		return err
	}

	r.mu.Lock()
	if r.cmd != nil {
		r.mu.Unlock()
		return errors.New("虚拟 USB 桥接已在运行，请先停止后再启动")
	}
	bin := r.status.BinaryPath
	if bin == "" {
		bin = FindSiblingBridgeBinary()
	}
	if bin == "" {
		r.mu.Unlock()
		return errors.New("未找到 dap-usb.exe，请确保与 dap-usb-gui.exe 在同一目录")
	}
	if st, err := os.Stat(bin); err != nil || st.IsDir() {
		r.mu.Unlock()
		return fmt.Errorf("dap-usb.exe 不可用: %s", bin)
	}

	args := cfg.BuildArgs()
	cmd := exec.Command(bin, args...)
	cmd.Dir = filepath.Dir(bin)
	configureBridgeSysProcAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		r.mu.Unlock()
		return err
	}
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = pw.Close()
		_ = pr.Close()
		r.mu.Unlock()
		return fmt.Errorf("启动 dap-usb.exe 失败: %w", err)
	}

	r.cmd = cmd
	r.stopping = false
	r.activeInvite = effectiveInvite
	r.activePairKey = cfg.PairKey
	done := make(chan struct{})
	r.doneCh = done
	initialState := "starting"
	initialPath := ""
	if cfg.Mode == "tailcat" && !cfg.AllowRelay {
		initialState = "waiting_direct"
		initialPath = "waiting"
	}
	r.status = BridgeStatus{
		State:          initialState,
		Running:        true,
		PID:            cmd.Process.Pid,
		StartedAtUnix:  time.Now().Unix(),
		Mode:           cfg.Mode,
		PathMode:       initialPath,
		USBMode:        cfg.USBMode,
		WithCDC:        cfg.WithCDC,
		ListenAddr:     cfg.Listen,
		VirtualSerial:  "ESP32S3-NET-0001",
		CommandPreview: cfg.PreviewCommand(),
		BinaryPath:     bin,
	}
	r.appendLogLocked("info", "[GUI] 启动命令: "+cfg.PreviewCommand())
	r.broadcastLocked(SSEEvent{Type: "status", Status: r.copyStatusLocked()})
	r.mu.Unlock()

	if cfg.Mode == "tailcat" {
		go func(inv string) {
			_, _ = io.WriteString(stdin, inv+"\n")
			_ = stdin.Close()
		}(effectiveInvite)
	} else {
		_ = stdin.Close()
	}

	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 4096), 64*1024)
		for sc.Scan() {
			r.ingestRawLine(sc.Text())
		}
		_ = pr.Close()
	}()

	go func() {
		waitErr := cmd.Wait()
		_ = pw.Close()
		<-logsDone
		exitCode := 0
		if waitErr != nil {
			var ee *exec.ExitError
			if errors.As(waitErr, &ee) {
				exitCode = ee.ExitCode()
			} else {
				exitCode = -1
			}
		}

		r.mu.Lock()
		wasStopping := r.stopping
		r.cmd = nil
		r.stopping = false
		r.activeInvite = ""
		r.activePairKey = ""
		r.status.Running = false
		r.status.ProbeConnected = false
		r.status.PathMode = ""
		r.status.PathEndpoint = ""
		r.status.PID = 0
		r.status.ExitCode = &exitCode
		if wasStopping || exitCode == 0 {
			r.status.State = "idle"
			r.appendLogLocked("info", fmt.Sprintf("[GUI] dap-usb.exe 已停止 (exit=%d)", exitCode))
		} else {
			r.status.State = "error"
			if r.status.LastError == "" {
				r.status.LastError = fmt.Sprintf("进程异常退出 (exit=%d)", exitCode)
			}
			r.appendLogLocked("err", fmt.Sprintf("[GUI] dap-usb.exe 异常退出 (exit=%d)", exitCode))
		}
		r.broadcastLocked(SSEEvent{Type: "status", Status: r.copyStatusLocked()})
		close(done)
		r.mu.Unlock()
	}()

	return nil
}

func (r *BridgeRunner) ingestRawLine(raw string) {
	line := strings.TrimSpace(strings.TrimRight(raw, "\r\n"))
	if line == "" {
		return
	}
	// Strip the interactive stdin prompt prefix if emitted before newline.
	line = strings.TrimPrefix(line, "Paste ESP32 Tailcat invite (tc...): ")
	if line == "" {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	clean := redactLine(line, r.activeInvite, r.activePairKey)
	level := classifyLogLevel(clean)
	changed := false

	if strings.Contains(clean, "waiting up to 60s for two consecutive direct UDP probes") {
		r.status.State = "waiting_direct"
		r.status.PathMode = "waiting"
		changed = true
	}
	if m := waitPathRe.FindStringSubmatch(clean); len(m) == 2 {
		r.status.LastWaitInfo = m[1]
		if strings.Contains(m[1], "P2P UDP direct") {
			r.status.PathMode = "direct"
		} else if strings.Contains(m[1], "DERP relay") {
			r.status.PathMode = "relay"
		}
		changed = true
	}
	if m := portmapOKRe.FindStringSubmatch(clean); len(m) == 2 {
		r.status.PortmapInfo = strings.TrimSpace(m[1])
		changed = true
	}
	if strings.Contains(clean, "probe connection lost") || strings.Contains(clean, "probe reconnect attempt failed") {
		r.status.ProbeConnected = false
		if r.status.Running {
			r.status.PathMode = "reconnecting"
		}
		changed = true
	}
	if m := usbListenRe.FindStringSubmatch(clean); len(m) == 3 {
		r.status.ListenAddr = m[1]
		if r.status.State != "attached" {
			r.status.State = "listening"
		}
		changed = true
	}
	if m := lanDirectRe.FindStringSubmatch(clean); len(m) == 2 {
		if r.status.ProbeConnected {
			r.status.PathMode = "lan"
		}
		r.status.PathEndpoint = m[1]
		changed = true
	}
	if m := probeConnRe.FindStringSubmatch(clean); len(m) == 5 {
		r.status.ProbeConnected = true
		r.status.LastError = ""
		r.status.BoardName = strings.TrimSpace(m[1])
		r.status.NegotiatedSize, _ = strconv.Atoi(m[2])
		r.status.NegotiatedCnt, _ = strconv.Atoi(m[3])
		r.status.WithCDC = m[4] == "true"
		if r.status.Mode == "lan" || r.status.Mode == "discover" {
			r.status.PathMode = "lan"
		} else if r.status.PathMode == "reconnecting" {
			r.status.PathMode = ""
		}
		changed = true
	}
	if m := usbAttachRe.FindStringSubmatch(clean); len(m) == 4 {
		r.status.State = "attached"
		r.status.USBMode = m[1]
		r.status.WithCDC = m[3] == "true"
		changed = true
	}
	if strings.Contains(clean, "virtual device detached") && r.status.Running && !r.stopping {
		r.status.State = "listening"
		changed = true
	}
	if m := meowRTTRe.FindStringSubmatch(clean); len(m) == 2 {
		if ms, ok := parseDurationMS(m[1]); ok && r.status.LastRTTMS == nil {
			r.status.LastRTTMS = &ms
			r.status.LastRTTText = m[1]
			changed = true
		}
	}
	if m := pathLogRe.FindStringSubmatch(clean); len(m) >= 3 {
		if strings.HasPrefix(m[1], "P2P") {
			r.status.PathMode = "direct"
		} else {
			r.status.PathMode = "relay"
		}
		r.status.PathEndpoint = strings.TrimSpace(m[2])
		if len(m) >= 4 && m[3] != "" {
			r.status.LastRTTText = m[3]
			if ms, ok := parseDurationMS(m[3]); ok {
				r.status.LastRTTMS = &ms
				r.status.RTTHistory = append(r.status.RTTHistory, RTTSample{
					Time: time.Now().Format("15:04:05"),
					MS:   ms,
					Mode: r.status.PathMode,
				})
				if len(r.status.RTTHistory) > maxRTTHistory {
					r.status.RTTHistory = append([]RTTSample(nil), r.status.RTTHistory[len(r.status.RTTHistory)-maxRTTHistory:]...)
				}
			}
		}
		changed = true
	}
	if level == "err" {
		r.status.LastError = clean
		changed = true
	}

	r.appendLogLocked(level, clean)
	if changed {
		r.broadcastLocked(SSEEvent{Type: "status", Status: r.copyStatusLocked()})
	}
}

func (r *BridgeRunner) Stop() error {
	r.mu.Lock()
	cmd := r.cmd
	done := r.doneCh
	if cmd == nil {
		r.mu.Unlock()
		return nil
	}
	r.stopping = true
	r.status.State = "stopping"
	r.appendLogLocked("info", "[GUI] 正在优雅停止并卸载虚拟 USB...")
	r.broadcastLocked(SSEEvent{Type: "status", Status: r.copyStatusLocked()})
	pid := cmd.Process.Pid
	r.mu.Unlock()

	// Try graceful Ctrl-Break first so dap-usb.exe can run its own usbip detach.
	_ = sendGracefulBreak(pid)

	select {
	case <-done:
	case <-time.After(4 * time.Second):
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			return errors.New("等待桥接进程退出超时，请检查进程状态")
		}
	}

	return nil
}
