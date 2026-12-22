package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/transport"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/usbip"
)

type USBIPPortInfo struct {
	Port   string `json:"port"`
	Detail string `json:"detail"`
	Local  bool   `json:"local"`
}

type RouteInfo struct {
	InterfaceAlias  string `json:"interfaceAlias"`
	NextHop         string `json:"nextHop"`
	RouteMetric     int    `json:"routeMetric"`
	InterfaceMetric int    `json:"interfaceMetric"`
	IsTUN           bool   `json:"isTun"`
}

type SerialPortInfo struct {
	DeviceID string `json:"deviceId"`
	Name     string `json:"name"`
}

type DiagReport struct {
	CheckedAt         string           `json:"checkedAt"`
	BridgePath        string           `json:"bridgePath"`
	BridgeFound       bool             `json:"bridgeFound"`
	BridgeSHA256Short string           `json:"bridgeSha256Short"`
	USBIPPath         string           `json:"usbipPath"`
	USBIPFound        bool             `json:"usbipFound"`
	USBIPError        string           `json:"usbipError,omitempty"`
	USBIPPorts        []USBIPPortInfo  `json:"usbipPorts"`
	FirewallOK        bool             `json:"firewallOk"`
	FirewallRuleName  string           `json:"firewallRuleName"`
	FirewallNote      string           `json:"firewallNote"`
	FirewallCommand   string           `json:"firewallCommand"`
	Routes            []RouteInfo      `json:"routes"`
	TUNActive         bool             `json:"tunActive"`
	TUNWarning        string           `json:"tunWarning"`
	SerialPorts       []SerialPortInfo `json:"serialPorts"`
	ProbeDrives       []ProbeDriveInfo `json:"probeDrives"`
}

type ProbeDriveInfo struct {
	Drive      string `json:"drive"` // e.g. "I:"
	Label      string `json:"label"`
	HasWifi    bool   `json:"hasWifi"`
	HasLed     bool   `json:"hasLed"`
	HasTailcat bool   `json:"hasTailcat"`
	HasDetails bool   `json:"hasDetails"`
	IsLikely   bool   `json:"isLikely"`
}

type WifiConfig struct {
	SSID                string `json:"ssid"`
	Pass                string `json:"pass,omitempty"`
	HasPass             bool   `json:"hasPass"`
	KeepExistingPass    bool   `json:"keepExistingPass,omitempty"`
	PairKey             string `json:"pairKey,omitempty"`
	HasPairKey          bool   `json:"hasPairKey"`
	KeepExistingPairKey bool   `json:"keepExistingPairKey,omitempty"`
	Tailcat             bool   `json:"tailcat"`
	DerpHost            string `json:"derpHost"`
	DerpIP              string `json:"derpIp"`
	DerpPort            int    `json:"derpPort"`
	StunPort            int    `json:"stunPort"`
	VerifyCert          bool   `json:"verifyCert"`
	Portmap             string `json:"portmap"` // "lease" | "discover" | "off"
	SNTP                string `json:"sntp"`
	Exists              bool   `json:"exists"`
}

// LedConfig maps to the standalone /usb/led.txt file on the probe U-disk.
type LedConfig struct {
	Brightness *int   `json:"brightness,omitempty"`
	USB        string `json:"usb"`
	Wifi       string `json:"wifi"`
	Ready      string `json:"ready"`
	Linked     string `json:"linked"`
	Debug      string `json:"debug"`
	Prog       string `json:"prog"`
	Error      string `json:"error"`
	Exists     bool   `json:"exists"`
}

const (
	defaultLedBrightness = 25
	defaultLedUSB        = "#2266FF"
	defaultLedWifi       = "#FFB800"
	defaultLedReady      = "#00CC44"
	defaultLedLinked     = "#00E5FF"
	defaultLedDebug      = "#AA00FF"
	defaultLedProg       = "#FF5500"
	defaultLedError      = "#FF1122"
)

func intPtr(v int) *int { return &v }

func normalizeHexColor(raw, fallback string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback, nil
	}
	s = strings.TrimPrefix(s, "#")
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		s = s[2:]
	}
	if len(s) == 3 {
		s = string([]byte{s[0], s[0], s[1], s[1], s[2], s[2]})
	}
	if len(s) != 6 {
		return "", fmt.Errorf("颜色值 %q 格式无效（请使用 #RRGGBB）", raw)
	}
	for i := 0; i < 6; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", fmt.Errorf("颜色值 %q 包含非十六进制字符", raw)
		}
	}
	return "#" + strings.ToUpper(s), nil
}

var (
	portNumLineRe = regexp.MustCompile(`(?im)^\s*Port\s+(\d+)\b`)
	driveLetterRe = regexp.MustCompile(`^[A-Za-z]:$`)
	tunHintRe     = regexp.MustCompile(`(?i)\b(dpn|tun|utun|wintun|clash|sing-?box|mihomo|v2ray|wireguard|tailscale|vpn|nekobox|flclash)\d*\b`)
)

func parseUSBIPPorts(output string) []USBIPPortInfo {
	output = strings.TrimSpace(output)
	if output == "" {
		return []USBIPPortInfo{}
	}
	idxs := portNumLineRe.FindAllStringSubmatchIndex(output, -1)
	if len(idxs) == 0 {
		return []USBIPPortInfo{}
	}
	out := make([]USBIPPortInfo, 0, len(idxs))
	for i, loc := range idxs {
		start := loc[0]
		end := len(output)
		if i+1 < len(idxs) {
			end = idxs[i+1][0]
		}
		blk := strings.TrimSpace(output[start:end])
		port := output[loc[2]:loc[3]]
		summary := strings.Join(strings.Fields(blk), " ")
		if len(summary) > 180 {
			summary = summary[:180] + "..."
		}
		out = append(out, USBIPPortInfo{
			Port:   port,
			Detail: summary,
			Local:  strings.Contains(blk, "127.0.0.1"),
		})
	}
	return out
}

func runHiddenCommand(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	configureHiddenSysProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func ListUSBIPPorts(usbipOverride string) (string, []USBIPPortInfo, error) {
	bin, err := usbip.FindUSBIPBinary(usbipOverride)
	if err != nil {
		return "", []USBIPPortInfo{}, err
	}
	out, runErr := runHiddenCommand(6*time.Second, bin, "port")
	if runErr != nil {
		return bin, []USBIPPortInfo{}, fmt.Errorf("usbip port 失败: %v (%s)", runErr, strings.TrimSpace(out))
	}
	return bin, parseUSBIPPorts(out), nil
}

func DetachUSBIPPort(usbipOverride, port string) error {
	port = strings.TrimSpace(port)
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("无效的端口号: %q", port)
	}
	bin, err := usbip.FindUSBIPBinary(usbipOverride)
	if err != nil {
		return err
	}
	out, runErr := runHiddenCommand(8*time.Second, bin, "detach", "-p", port)
	if runErr != nil {
		return fmt.Errorf("卸载端口 %s 失败: %v (%s)", port, runErr, strings.TrimSpace(out))
	}
	return nil
}

func DetachLocalUSBIP(usbipOverride string) ([]string, error) {
	bin, ports, err := ListUSBIPPorts(usbipOverride)
	if err != nil {
		return nil, err
	}
	var detached []string
	for _, p := range ports {
		if !p.Local {
			continue
		}
		if _, derr := runHiddenCommand(6*time.Second, bin, "detach", "-p", p.Port); derr == nil {
			detached = append(detached, p.Port)
		}
	}
	return detached, nil
}

func fileSHA256Short(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func firewallRuleCommand(bridgePath string) string {
	if bridgePath == "" {
		bridgePath = `.\dap-usb.exe`
	}
	return fmt.Sprintf(`New-NetFirewallRule -DisplayName "DAPLink dap-usb UDP" -Direction Inbound -Action Allow -Protocol UDP -Program "%s"`, bridgePath)
}

func RunDiagnostics(bridgePath, usbipOverride string) DiagReport {
	rep := DiagReport{
		CheckedAt:        time.Now().Format("15:04:05"),
		BridgePath:       bridgePath,
		FirewallRuleName: "DAPLink dap-usb UDP",
		FirewallCommand:  firewallRuleCommand(bridgePath),
		USBIPPorts:       []USBIPPortInfo{},
		Routes:           []RouteInfo{},
		SerialPorts:      []SerialPortInfo{},
		ProbeDrives:      ListProbeDrives(),
	}

	if bridgePath != "" {
		if st, err := os.Stat(bridgePath); err == nil && !st.IsDir() {
			rep.BridgeFound = true
			rep.BridgeSHA256Short = fileSHA256Short(bridgePath)
		}
	}

	if bin, ports, err := ListUSBIPPorts(usbipOverride); err == nil {
		rep.USBIPPath = bin
		rep.USBIPFound = true
		rep.USBIPPorts = ports
	} else {
		rep.USBIPPath = bin
		rep.USBIPError = err.Error()
	}

	if runtime.GOOS == "windows" {
		queryWindowsNetworkAndPorts(&rep)
	}
	return rep
}

var winEnvVarRe = regexp.MustCompile(`%([^%]+)%`)

func expandWinEnvVars(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	return winEnvVarRe.ReplaceAllStringFunc(s, func(tok string) string {
		key := tok[1 : len(tok)-1]
		if v := os.Getenv(key); v != "" {
			return v
		}
		return tok
	})
}

// matchWindowsFirewallRuleValue parses a pipe-delimited Windows Firewall registry rule string
// (e.g. "v2.30|Action=Allow|Active=TRUE|Dir=In|Protocol=17|App=H:\...\dap-usb.exe|Name=DAPLink dap-usb UDP|")
// and reports whether it allows inbound UDP traffic for bridgePath.
func matchWindowsFirewallRuleValue(rawRule, bridgePath string) (bool, string) {
	if rawRule == "" || strings.TrimSpace(bridgePath) == "" {
		return false, ""
	}
	// Quick case-insensitive prefilter before splitting thousands of unrelated rules.
	baseLower := strings.ToLower(filepath.Base(bridgePath))
	if !strings.Contains(strings.ToLower(rawRule), baseLower) {
		return false, ""
	}

	var active, allow, dirIn bool
	protoOK := true // Omitted Protocol= in Windows Firewall rules means Any protocol.
	var appPath, ruleName string

	for _, part := range strings.Split(rawRule, "|") {
		kv := strings.SplitN(part, "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		switch k {
		case "active":
			active = strings.EqualFold(v, "true")
		case "action":
			allow = strings.EqualFold(v, "allow")
		case "dir":
			dirIn = strings.EqualFold(v, "in")
		case "protocol":
			// 17 = UDP, 256 / Any = all protocols.
			protoOK = v == "17" || v == "256" || strings.EqualFold(v, "udp") || strings.EqualFold(v, "any")
		case "app":
			appPath = expandWinEnvVars(v)
		case "name":
			ruleName = v
		}
	}
	if !active || !allow || !dirIn || !protoOK || appPath == "" {
		return false, ""
	}
	if !strings.EqualFold(filepath.Clean(appPath), filepath.Clean(bridgePath)) {
		return false, ""
	}
	if ruleName == "" || strings.HasPrefix(ruleName, "@") {
		ruleName = "DAPLink dap-usb UDP"
	}
	return true, ruleName
}

// queryWindowsNetworkAndPorts queries COM ports, default IPv4 routes, and Windows Firewall rules
// strictly in-process via Win32 APIs — spawning ZERO external console or PowerShell processes.
func queryWindowsNetworkAndPorts(rep *DiagReport) {
	rep.SerialPorts = listWindowsSerialPorts()
	rep.Routes = listWindowsDefaultRoutes()
	if len(rep.Routes) > 0 && rep.Routes[0].IsTUN {
		rep.TUNActive = true
		rep.TUNWarning = fmt.Sprintf("检测到默认路由优先经过虚拟 TUN 网卡 %q (%s)。部分代理 TUN 会改写 UDP 源端口导致对称 NAT。建议临时关闭 TUN 以尝试 P2P 直连，或勾选「无线闪断自动 DERP 兜底」。",
			rep.Routes[0].InterfaceAlias, rep.Routes[0].NextHop)
	}

	if rep.BridgePath != "" {
		if ok, fwName := checkWindowsFirewallRule(rep.BridgePath); ok {
			rep.FirewallOK = true
			rep.FirewallRuleName = fwName
			rep.FirewallNote = fmt.Sprintf("已匹配入站 UDP 放行规则：%s", fwName)
		} else {
			rep.FirewallNote = "未检测到针对当前 dap-usb.exe 路径的入站 UDP 放行规则（公用网络下跨网 P2P 打洞建议放行）"
		}
	}
}

func AddFirewallRuleElevated(bridgePath string) error {
	if bridgePath == "" {
		return errors.New("未找到 dap-usb.exe")
	}
	abs, err := filepath.Abs(bridgePath)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || st.IsDir() {
		return fmt.Errorf("dap-usb.exe 不存在: %s", abs)
	}
	// Use native netsh.exe via hidden cmd.exe so zero PowerShell window ever appears.
	cmdLine := fmt.Sprintf(
		`/c netsh advfirewall firewall delete rule name="DAPLink dap-usb UDP" >nul 2>&1 & netsh advfirewall firewall add rule name="DAPLink dap-usb UDP" dir=in action=allow protocol=UDP program="%s" enable=yes >nul`,
		abs,
	)
	return shellExecuteRunAsHidden("cmd.exe", cmdLine, filepath.Dir(abs))
}

func UpdateDriverElevated(bridgePath string) error {
	if bridgePath == "" {
		return errors.New("未找到 dap-usb.exe")
	}
	abs, err := filepath.Abs(bridgePath)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || st.IsDir() {
		return fmt.Errorf("dap-usb.exe 不存在: %s", abs)
	}
	cmdLine := fmt.Sprintf(`/c ""%s" -update-driver & echo. & pause"`, abs)
	return shellExecuteRunAs("cmd.exe", cmdLine, filepath.Dir(abs))
}

func DiscoverLANProbes(ctx context.Context, timeout time.Duration) ([]transport.DiscoveredProbe, error) {
	if timeout <= 0 {
		timeout = 1400 * time.Millisecond
	}
	out, err := transport.DiscoverLAN(ctx, timeout)
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []transport.DiscoveredProbe{}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out, nil
}

func normalizeDrive(raw string) (string, error) {
	d := strings.ToUpper(strings.TrimRight(strings.TrimSpace(raw), `\/`))
	if !driveLetterRe.MatchString(d) {
		return "", fmt.Errorf("无效的盘符: %q（示例：I:）", raw)
	}
	return d, nil
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func ListProbeDrives() []ProbeDriveInfo {
	if runtime.GOOS != "windows" {
		return []ProbeDriveInfo{}
	}
	out := []ProbeDriveInfo{}
	for ch := 'D'; ch <= 'Z'; ch++ {
		drive := fmt.Sprintf("%c:", ch)
		root := drive + `\`
		if winGetDriveType(root) != driveRemovable {
			continue
		}
		label := winGetVolumeLabel(root)
		hasWifi := fileExists(filepath.Join(root, "wifi.txt"))
		hasLed := fileExists(filepath.Join(root, "led.txt"))
		hasTailcat := fileExists(filepath.Join(root, "TAILCAT.TXT"))
		hasDetails := fileExists(filepath.Join(root, "DETAILS.TXT"))
		upperLabel := strings.ToUpper(label)
		likely := hasTailcat || hasDetails || hasWifi || hasLed || strings.Contains(upperLabel, "DAP") || strings.Contains(upperLabel, "ESP")
		out = append(out, ProbeDriveInfo{
			Drive:      drive,
			Label:      label,
			HasWifi:    hasWifi,
			HasLed:     hasLed,
			HasTailcat: hasTailcat,
			HasDetails: hasDetails,
			IsLikely:   likely,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsLikely != out[j].IsLikely {
			return out[i].IsLikely
		}
		return out[i].Drive < out[j].Drive
	})
	return out
}

func validateRemovableProbeDrive(raw string) (string, error) {
	drive, err := normalizeDrive(raw)
	if err != nil {
		return "", err
	}
	root := drive + `\`
	if runtime.GOOS == "windows" {
		if winGetDriveType(root) != driveRemovable {
			return "", fmt.Errorf("拒绝访问非可移动磁盘 %s（仅允许操作探针 U 盘）", drive)
		}
	}
	return root, nil
}

func ReadProbeInvite(driveRaw string) (string, error) {
	root, err := validateRemovableProbeDrive(driveRaw)
	if err != nil {
		return "", err
	}
	return parseInviteFile(filepath.Join(root, "TAILCAT.TXT"))
}

func parseInviteFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("读取 TAILCAT.TXT 失败: %w", err)
	}
	text := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if strings.HasPrefix(line, "invite=") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "invite="))
			if strings.HasPrefix(val, "tc") && len(val) >= 16 {
				return val, nil
			}
		}
	}
	return "", errors.New("TAILCAT.TXT 中未找到有效的 invite=tc... 邀请码")
}

func DefaultWifiConfig() WifiConfig {
	return WifiConfig{
		Tailcat:    true,
		DerpPort:   443,
		StunPort:   3478,
		VerifyCert: true,
		Portmap:    "discover",
	}
}

func parseWifiText(raw string) (WifiConfig, string) {
	cfg, existingPass, _ := parseWifiTextFull(raw)
	return cfg, existingPass
}

func splitWifiLine(line string) (string, string, bool) {
	return strings.Cut(strings.TrimLeft(strings.TrimPrefix(line, "\xef\xbb\xbf"), " \t"), "=")
}

func parseWifiTextFull(raw string) (WifiConfig, string, string) {
	cfg := DefaultWifiConfig()
	cfg.Exists = true
	existingPass := ""
	existingPairKey := ""
	text := strings.TrimPrefix(raw, "\xef\xbb\xbf")
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := splitWifiLine(line)
		if !ok {
			continue
		}
		switch k {
		case "ssid":
			cfg.SSID = v
		case "pass":
			existingPass = v
			cfg.HasPass = v != ""
		case "pair_key":
			existingPairKey = normalizePairKey(v)
			cfg.HasPairKey = existingPairKey != ""
		case "tailcat":
			cfg.Tailcat = v != "0" && v != "f" && v != "F" && !strings.EqualFold(v, "false")
		case "derp_host":
			cfg.DerpHost = v
		case "derp_ip":
			cfg.DerpIP = v
		case "derp_port":
			if p, err := strconv.Atoi(v); err == nil && p > 0 && p <= 65535 {
				cfg.DerpPort = p
			}
		case "stun_port":
			if p, err := strconv.Atoi(v); err == nil && p >= 0 && p <= 65535 {
				cfg.StunPort = p
			}
		case "verify_cert":
			cfg.VerifyCert = v != "0" && v != "f" && v != "F" && !strings.EqualFold(v, "false")
		case "portmap":
			if v == "lease" || v == "discover" || v == "off" {
				cfg.Portmap = v
			}
		case "sntp":
			cfg.SNTP = v
		}
	}
	return cfg, existingPass, existingPairKey
}

var managedWifiKeys = map[string]bool{
	"ssid": true, "pass": true, "pair_key": true, "tailcat": true,
	"derp_host": true, "derp_ip": true, "derp_port": true, "stun_port": true,
	"verify_cert": true, "portmap": true, "sntp": true, "relay": true,
	"led_brightness": true, "led_usb": true, "led_wifi": true, "led_ready": true,
	"led_linked": true, "led_debug": true, "led_prog": true, "led_error": true,
}

func renderWifiText(cfg WifiConfig, existingRaw string) (string, error) {
	cfg.PairKey = normalizePairKey(cfg.PairKey)
	cfg.SSID = strings.TrimRight(cfg.SSID, "\r\n")
	if strings.TrimSpace(cfg.SSID) == "" {
		return "", errors.New("Wi-Fi SSID 不能为空")
	}
	for label, val := range map[string]string{
		"ssid": cfg.SSID, "pass": cfg.Pass, "pair_key": cfg.PairKey, "derp_host": cfg.DerpHost,
		"derp_ip": cfg.DerpIP, "sntp": cfg.SNTP,
	} {
		if strings.ContainsAny(val, "\r\n") {
			return "", fmt.Errorf("字段 %s 不能包含换行符", label)
		}
	}
	if cfg.DerpIP != "" && net.ParseIP(strings.TrimSpace(cfg.DerpIP)).To4() == nil {
		return "", errors.New("derp_ip 必须是有效的 IPv4 地址")
	}
	if cfg.DerpPort <= 0 || cfg.DerpPort > 65535 {
		cfg.DerpPort = 443
	}
	if cfg.StunPort < 0 || cfg.StunPort > 65535 {
		cfg.StunPort = 3478
	}
	switch cfg.Portmap {
	case "lease", "discover", "off":
	default:
		cfg.Portmap = "discover"
	}

	_, oldPass, oldPairKey := parseWifiTextFull(existingRaw)
	finalPass := cfg.Pass
	if finalPass == "" && cfg.KeepExistingPass {
		finalPass = oldPass
	}
	finalPairKey := cfg.PairKey
	if finalPairKey == "" && cfg.KeepExistingPairKey {
		finalPairKey = oldPairKey
	}
	if err := validatePairKey(finalPairKey); err != nil {
		return "", err
	}

	var preserved []string
	if existingRaw != "" {
		text := strings.TrimPrefix(existingRaw, "\xef\xbb\xbf")
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimRight(line, "\r")
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			if strings.HasPrefix(trimmed, "#") {
				preserved = append(preserved, line)
				continue
			}
			if k, _, ok := splitWifiLine(line); ok && !managedWifiKeys[k] {
				preserved = append(preserved, line)
			}
		}
	}

	var b strings.Builder
	b.WriteString("ssid=" + cfg.SSID + "\n")
	b.WriteString("pass=" + finalPass + "\n")
	if cfg.Tailcat {
		b.WriteString("tailcat=1\n")
	} else {
		b.WriteString("tailcat=0\n")
	}
	if finalPairKey != "" {
		b.WriteString("pair_key=" + finalPairKey + "\n")
	}
	if strings.TrimSpace(cfg.DerpHost) != "" {
		b.WriteString("derp_host=" + strings.TrimSpace(cfg.DerpHost) + "\n")
	}
	if strings.TrimSpace(cfg.DerpIP) != "" {
		b.WriteString("derp_ip=" + strings.TrimSpace(cfg.DerpIP) + "\n")
	}
	if strings.TrimSpace(cfg.DerpHost) != "" || strings.TrimSpace(cfg.DerpIP) != "" || cfg.DerpPort != 443 {
		b.WriteString("derp_port=" + strconv.Itoa(cfg.DerpPort) + "\n")
	}
	if strings.TrimSpace(cfg.DerpHost) != "" || strings.TrimSpace(cfg.DerpIP) != "" || cfg.StunPort != 3478 {
		b.WriteString("stun_port=" + strconv.Itoa(cfg.StunPort) + "\n")
	}
	if cfg.VerifyCert {
		b.WriteString("verify_cert=1\n")
	} else {
		b.WriteString("verify_cert=0\n")
	}
	b.WriteString("portmap=" + cfg.Portmap + "\n")
	if strings.TrimSpace(cfg.SNTP) != "" {
		b.WriteString("sntp=" + strings.TrimSpace(cfg.SNTP) + "\n")
	}
	for _, line := range preserved {
		b.WriteString(line + "\n")
	}
	return b.String(), nil
}

func ReadProbeWifiConfig(driveRaw string) (WifiConfig, error) {
	root, err := validateRemovableProbeDrive(driveRaw)
	if err != nil {
		return WifiConfig{}, err
	}
	path := filepath.Join(root, "wifi.txt")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := DefaultWifiConfig()
			cfg.Exists = false
			return cfg, nil
		}
		return WifiConfig{}, fmt.Errorf("读取 wifi.txt 失败: %w", err)
	}
	cfg, _ := parseWifiText(string(raw))
	cfg.Pass = ""    // Never expose plaintext Wi-Fi password on read.
	cfg.PairKey = "" // Never expose plaintext pair_key on read.
	return cfg, nil
}

func WriteProbeWifiConfig(driveRaw string, cfg WifiConfig) error {
	root, err := validateRemovableProbeDrive(driveRaw)
	if err != nil {
		return err
	}
	return writeWifiFile(filepath.Join(root, "wifi.txt"), cfg)
}

func writeWifiFile(path string, cfg WifiConfig) error {
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("读取原 wifi.txt 失败，已取消写入: %w", err)
	}
	rendered, err := renderWifiText(cfg, string(raw))
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("写入 wifi.txt 失败: %w", err)
	}
	if _, err := f.WriteString(rendered); err != nil {
		_ = f.Close()
		return fmt.Errorf("写入 wifi.txt 数据失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("刷新 U 盘缓存失败: %w", err)
	}
	return f.Close()
}

func DefaultLedConfig() LedConfig {
	return LedConfig{
		Brightness: intPtr(defaultLedBrightness),
		USB:        defaultLedUSB,
		Wifi:       defaultLedWifi,
		Ready:      defaultLedReady,
		Linked:     defaultLedLinked,
		Debug:      defaultLedDebug,
		Prog:       defaultLedProg,
		Error:      defaultLedError,
	}
}

func parseLedText(raw string) LedConfig {
	cfg := DefaultLedConfig()
	cfg.Exists = true
	text := strings.TrimPrefix(raw, "\xef\xbb\xbf")
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		k = strings.TrimPrefix(k, "led_")
		switch k {
		case "brightness":
			if pct, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				if pct < 0 {
					pct = 0
				} else if pct > 100 {
					pct = 100
				}
				cfg.Brightness = intPtr(pct)
			}
		case "usb":
			if c, err := normalizeHexColor(v, defaultLedUSB); err == nil {
				cfg.USB = c
			}
		case "wifi":
			if c, err := normalizeHexColor(v, defaultLedWifi); err == nil {
				cfg.Wifi = c
			}
		case "ready":
			if c, err := normalizeHexColor(v, defaultLedReady); err == nil {
				cfg.Ready = c
			}
		case "linked":
			if c, err := normalizeHexColor(v, defaultLedLinked); err == nil {
				cfg.Linked = c
			}
		case "debug":
			if c, err := normalizeHexColor(v, defaultLedDebug); err == nil {
				cfg.Debug = c
			}
		case "prog":
			if c, err := normalizeHexColor(v, defaultLedProg); err == nil {
				cfg.Prog = c
			}
		case "error":
			if c, err := normalizeHexColor(v, defaultLedError); err == nil {
				cfg.Error = c
			}
		}
	}
	return cfg
}

var managedLedKeys = map[string]bool{
	"brightness": true, "usb": true, "wifi": true, "ready": true,
	"linked": true, "debug": true, "prog": true, "error": true,
	"led_brightness": true, "led_usb": true, "led_wifi": true, "led_ready": true,
	"led_linked": true, "led_debug": true, "led_prog": true, "led_error": true,
}

func renderLedText(cfg LedConfig, existingRaw string) (string, error) {
	bright := defaultLedBrightness
	if cfg.Brightness != nil {
		bright = *cfg.Brightness
		if bright < 0 {
			bright = 0
		} else if bright > 100 {
			bright = 100
		}
	}

	usb, err := normalizeHexColor(cfg.USB, defaultLedUSB)
	if err != nil {
		return "", err
	}
	wifi, err := normalizeHexColor(cfg.Wifi, defaultLedWifi)
	if err != nil {
		return "", err
	}
	ready, err := normalizeHexColor(cfg.Ready, defaultLedReady)
	if err != nil {
		return "", err
	}
	linked, err := normalizeHexColor(cfg.Linked, defaultLedLinked)
	if err != nil {
		return "", err
	}
	debugCol, err := normalizeHexColor(cfg.Debug, defaultLedDebug)
	if err != nil {
		return "", err
	}
	prog, err := normalizeHexColor(cfg.Prog, defaultLedProg)
	if err != nil {
		return "", err
	}
	errCol, err := normalizeHexColor(cfg.Error, defaultLedError)
	if err != nil {
		return "", err
	}

	var extra []string
	if existingRaw != "" {
		text := strings.TrimPrefix(existingRaw, "\xef\xbb\xbf")
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimRight(line, "\r")
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			if k, _, ok := strings.Cut(trimmed, "="); ok && !managedLedKeys[strings.ToLower(strings.TrimSpace(k))] {
				extra = append(extra, line)
			}
		}
	}

	var b strings.Builder
	b.WriteString("# ESP32-S3 DAPLink WS2812B 状态灯配置文件 (修改保存后按 RESET 键生效)\r\n")
	b.WriteString("# 全局亮度: 0~100 (0 = 关闭状态灯，默认 25)\r\n")
	b.WriteString("brightness=" + strconv.Itoa(bright) + "\r\n\r\n")
	b.WriteString("# 各运行状态 RGB 颜色 (#RRGGBB)\r\n")
	b.WriteString("usb=" + usb + "\r\n")
	b.WriteString("wifi=" + wifi + "\r\n")
	b.WriteString("ready=" + ready + "\r\n")
	b.WriteString("linked=" + linked + "\r\n")
	b.WriteString("debug=" + debugCol + "\r\n")
	b.WriteString("prog=" + prog + "\r\n")
	b.WriteString("error=" + errCol + "\r\n")
	for _, line := range extra {
		b.WriteString(line + "\r\n")
	}
	return b.String(), nil
}

func ReadProbeLedConfig(driveRaw string) (LedConfig, error) {
	root, err := validateRemovableProbeDrive(driveRaw)
	if err != nil {
		return LedConfig{}, err
	}
	path := filepath.Join(root, "led.txt")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg := DefaultLedConfig()
			cfg.Exists = false
			return cfg, nil
		}
		return LedConfig{}, fmt.Errorf("读取 led.txt 失败: %w", err)
	}
	return parseLedText(string(raw)), nil
}

func WriteProbeLedConfig(driveRaw string, cfg LedConfig) error {
	root, err := validateRemovableProbeDrive(driveRaw)
	if err != nil {
		return err
	}
	path := filepath.Join(root, "led.txt")
	var existing string
	if raw, rerr := os.ReadFile(path); rerr == nil {
		existing = string(raw)
	}
	rendered, err := renderLedText(cfg, existing)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("写入 led.txt 失败: %w", err)
	}
	if _, err := f.WriteString(rendered); err != nil {
		_ = f.Close()
		return fmt.Errorf("写入 led.txt 数据失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("刷新 U 盘缓存失败: %w", err)
	}
	return f.Close()
}
