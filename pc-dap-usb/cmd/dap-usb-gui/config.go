package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/pairkey"
)

// BridgeConfig covers every supported CLI flag of dap-usb.exe plus short pair_key derivation.
type BridgeConfig struct {
	Mode              string `json:"mode"`               // "tailcat" | "discover" | "lan"
	AuthMode          string `json:"authMode,omitempty"` // "pair_key" | "invite"
	Invite            string `json:"invite,omitempty"`
	HasInvite         bool   `json:"hasInvite,omitempty"`
	PairKey           string `json:"pairKey,omitempty"`
	HasPairKey        bool   `json:"hasPairKey,omitempty"`
	PairDerpHost      string `json:"pairDerpHost,omitempty"`
	PairDerpPort      int    `json:"pairDerpPort,omitempty"`
	PairStunPort      int    `json:"pairStunPort,omitempty"`
	PairInsecure      bool   `json:"pairInsecure,omitempty"`
	AllowRelay        bool   `json:"allowRelay"`
	GatewayPortmap    bool   `json:"gatewayPortmap"`
	LANHost           string `json:"lanHost"`
	Port              int    `json:"port"`
	Listen            string `json:"listen"`
	USBMode           string `json:"usbMode"` // "winusb" | "hid"
	PacketSize        int    `json:"packetSize"`
	PacketCount       int    `json:"packetCount"`
	WithCDC           bool   `json:"withCDC"`
	Attach            bool   `json:"attach"`
	USBIPBin          string `json:"usbipBin"`
	AutoInstallDriver bool   `json:"autoInstallDriver"`
	Verbose           bool   `json:"verbose"`
}

type Preset struct {
	ID          string       `json:"id"`
	Name        string       `json:"name"`
	Tag         string       `json:"tag"`
	Description string       `json:"description"`
	Config      BridgeConfig `json:"config"`
}

type SavedProfile struct {
	ID         string       `json:"id"`
	Name       string       `json:"name"`
	Config     BridgeConfig `json:"config"`
	InviteEnc  string       `json:"inviteEnc,omitempty"`
	PairKeyEnc string       `json:"pairKeyEnc,omitempty"`
}

type ProfileFile struct {
	ActiveID string         `json:"activeId"`
	Theme    string         `json:"theme,omitempty"`
	Profiles []SavedProfile `json:"profiles"`
}

func DefaultBridgeConfig() BridgeConfig {
	return BridgeConfig{
		Mode:              "tailcat",
		AllowRelay:        true,
		GatewayPortmap:    true,
		Port:              3240,
		Listen:            "127.0.0.1:3240",
		USBMode:           "winusb",
		PacketSize:        512,
		PacketCount:       8,
		WithCDC:           true,
		Attach:            true,
		AutoInstallDriver: true,
		Verbose:           false,
	}
}

func BuiltinPresets() []Preset {
	base := DefaultBridgeConfig()

	ocd := base
	ocd.PacketSize = 1088
	ocd.PacketCount = 16

	lan := base
	lan.Mode = "discover"
	lan.GatewayPortmap = false
	lan.PacketSize = 1088
	lan.PacketCount = 16

	strictDirect := base
	strictDirect.AllowRelay = false

	hid := base
	hid.AllowRelay = true
	hid.USBMode = "hid"
	hid.PacketSize = 64
	hid.PacketCount = 1
	hid.WithCDC = false

	return []Preset{
		{
			ID:          "keil-p2p",
			Name:        "Keil 跨网稳定高速",
			Tag:         "推荐",
			Description: "512B × 8，优先 P2P UDP 直连，无线抖动/换端口时无感兜底不断联。",
			Config:      base,
		},
		{
			ID:          "openocd-turbo",
			Name:        "OpenOCD 极限高速",
			Tag:         "高速",
			Description: "1088B × 16 单包 1 KiB 页，优先 P2P 直连 + 闪断自动自愈。",
			Config:      ocd,
		},
		{
			ID:          "lan-discover",
			Name:        "局域网自动发现",
			Tag:         "低延迟",
			Description: "UDP 3249 多轮广播扫描，探针晚开机或换 IP 也能后台自动重连。",
			Config:      lan,
		},
		{
			ID:          "strict-p2p",
			Name:        "严格直连检测",
			Tag:         "测速",
			Description: "连接前确认直连，连接后周期性检测路径，发现中继时断流。两次检测之间仍可能经过中继。",
			Config:      strictDirect,
		},
		{
			ID:          "hid-fallback",
			Name:        "HID v1 兼容模式",
			Tag:         "兜底",
			Description: "64B CMSIS-DAP v1 中断端点，适合极老版本 IDE 或驱动排查。",
			Config:      hid,
		},
	}
}

// Normalize enforces safe parameter bounds matching pc-dap-usb/cmd/dap-usb/main.go.
func (c *BridgeConfig) Normalize() {
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	switch c.Mode {
	case "tailcat", "discover", "lan":
	default:
		c.Mode = "tailcat"
	}
	c.Invite = strings.TrimSpace(c.Invite)
	c.PairKey = normalizePairKey(c.PairKey)
	c.PairDerpHost = strings.TrimSpace(c.PairDerpHost)
	if c.PairDerpPort < 1 || c.PairDerpPort > 65535 {
		c.PairDerpPort = pairkey.DefaultDERPPort
	}
	if c.PairStunPort < 0 || c.PairStunPort > 65535 {
		c.PairStunPort = pairkey.DefaultSTUNPort
	} else if c.PairStunPort == 0 && c.PairDerpHost == "" {
		c.PairStunPort = pairkey.DefaultSTUNPort
	}
	c.AuthMode = strings.ToLower(strings.TrimSpace(c.AuthMode))
	switch c.AuthMode {
	case "pair_key", "invite":
	default:
		if c.PairKey != "" || (c.HasPairKey && c.Invite == "" && !c.HasInvite) {
			c.AuthMode = "pair_key"
		} else if c.Invite != "" || c.HasInvite {
			c.AuthMode = "invite"
		} else {
			c.AuthMode = "pair_key"
		}
	}
	c.LANHost = strings.TrimSpace(c.LANHost)
	c.Listen = strings.TrimSpace(c.Listen)
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3240"
	}
	c.USBIPBin = strings.TrimSpace(c.USBIPBin)
	if c.Port < 1 || c.Port > 65535 {
		c.Port = 3240
	}
	c.USBMode = strings.ToLower(strings.TrimSpace(c.USBMode))
	if c.USBMode != "hid" {
		c.USBMode = "winusb"
	}
	if c.USBMode == "hid" {
		c.PacketSize = 64
		c.PacketCount = 1
	} else {
		if c.PacketSize < 64 {
			c.PacketSize = 64
		} else if c.PacketSize > 1088 {
			c.PacketSize = 1088
		}
		if c.PacketCount < 1 {
			c.PacketCount = 1
		} else if c.PacketCount > 16 {
			c.PacketCount = 16
		}
	}
	c.HasInvite = c.Invite != ""
	c.HasPairKey = c.PairKey != ""
}

func normalizePairKey(key string) string {
	return strings.Trim(key, " \t\r\n")
}

func validatePairKey(key string) error {
	if strings.ContainsAny(key, "\r\n") {
		return errors.New("配对口令不能包含换行符")
	}
	if key != "" && (len(key) < pairkey.MinLength || len(key) > pairkey.MaxLength) {
		return fmt.Errorf("配对口令长度须为 %d–%d 个 UTF-8 字节", pairkey.MinLength, pairkey.MaxLength)
	}
	return nil
}

// EffectiveInvite resolves or derives the self-contained tc... invite string for Tailcat mode.
func (c BridgeConfig) EffectiveInvite() (string, error) {
	c.Normalize()
	if c.Mode != "tailcat" {
		return "", nil
	}
	if c.AuthMode == "pair_key" {
		if c.PairKey == "" {
			return "", errors.New("请填写 6–127 个 UTF-8 字节的短配对口令（需与远端探针 wifi.txt 中的 pair_key=... 一致）")
		}
		if err := validatePairKey(c.PairKey); err != nil {
			return "", err
		}
		return pairkey.DeriveInvite(c.PairKey, pairkey.Options{
			DERPHost:   c.PairDerpHost,
			DERPPort:   uint16(c.PairDerpPort),
			STUNPort:   uint16(c.PairStunPort),
			VerifyCert: !c.PairInsecure,
		})
	}
	if c.Invite == "" {
		return "", errors.New("Tailcat 邀请码模式需要填写 tc... 邀请码（或切换为「短配对口令」免插 U 盘直连）")
	}
	if !strings.HasPrefix(c.Invite, "tc") || len(c.Invite) < 16 {
		return "", errors.New("邀请码格式无效，应为 tc 开头的 Tailcat 邀请串")
	}
	if strings.ContainsAny(c.Invite, "\r\n") {
		return "", errors.New("邀请码不能包含换行符")
	}
	return c.Invite, nil
}

// Validate checks fields required to actually start dap-usb.exe.
func (c BridgeConfig) Validate() error {
	c.Normalize()
	switch c.Mode {
	case "tailcat":
		if _, err := c.EffectiveInvite(); err != nil {
			return err
		}
	case "lan":
		if c.LANHost == "" {
			return errors.New("局域网指定 IP 模式需要填写探针 IP 或主机名")
		}
		if strings.ContainsAny(c.LANHost, " \t\r\n") {
			return errors.New("探针 IP/主机名不能包含空白字符")
		}
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("远端端口超出范围: %d", c.Port)
	}
	return c.validateListen()
}

func (c BridgeConfig) validateListen() error {
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil {
		return fmt.Errorf("本机 USB/IP 监听地址格式无效 (%q): %w", c.Listen, err)
	}
	if c.Attach && port != "3240" {
		return errors.New("自动挂载仅支持本机 USB/IP 监听端口 3240，请修改监听地址或关闭自动挂载")
	}
	return nil
}

// BuildArgs builds CLI flags for dap-usb.exe. Invite is intentionally NEVER put in argv
// (it is delivered via stdin so process listings cannot expose the key).
func (c BridgeConfig) BuildArgs() []string {
	c.Normalize()
	var args []string
	switch c.Mode {
	case "tailcat":
		args = append(args,
			"-tailcat",
			"-gateway-portmap="+strconv.FormatBool(c.GatewayPortmap),
			"-allow-relay="+strconv.FormatBool(c.AllowRelay),
		)
	case "discover":
		args = append(args, "-discover")
	case "lan":
		args = append(args, "-lan", c.LANHost)
	}

	args = append(args,
		"-port", strconv.Itoa(c.Port),
		"-listen", c.Listen,
		"-usb-mode", c.USBMode,
		"-packet-size", strconv.Itoa(c.PacketSize),
		"-packet-count", strconv.Itoa(c.PacketCount),
		"-with-cdc="+strconv.FormatBool(c.WithCDC),
		"-attach="+strconv.FormatBool(c.Attach),
		"-auto-install-driver="+strconv.FormatBool(c.AutoInstallDriver),
	)
	if c.USBIPBin != "" {
		args = append(args, "-usbip-bin", c.USBIPBin)
	}
	if c.Verbose {
		args = append(args, "-v")
	}
	return args
}

// PreviewCommand returns a human-friendly PowerShell command (never showing the raw invite).
func (c BridgeConfig) PreviewCommand() string {
	args := c.BuildArgs()
	quoted := make([]string, 0, len(args)+1)
	quoted = append(quoted, `.\dap-usb.exe`)
	for _, a := range args {
		if strings.ContainsAny(a, " \t\"") {
			quoted = append(quoted, `"`+strings.ReplaceAll(a, `"`, `\"`)+`"`)
		} else {
			quoted = append(quoted, a)
		}
	}
	cmd := strings.Join(quoted, " ")
	if c.Mode == "tailcat" {
		if c.AuthMode == "pair_key" {
			return cmd + "   # 由短配对口令本地派生密钥并通过 stdin 安全传入"
		}
		return cmd + "   # 邀请码通过 stdin 安全传入"
	}
	return cmd
}

// ProfileStore persists user profiles to %APPDATA%\DAPLink-USB\profiles.json with DPAPI secrets.
type ProfileStore struct {
	mu   sync.Mutex
	path string
	data ProfileFile
}

func defaultProfilePath() string {
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, "DAPLink-USB", "profiles.json")
	}
	return filepath.Join(".", "dap-usb-profiles.json")
}

func NewProfileStore(path string) (*ProfileStore, error) {
	if path == "" {
		path = defaultProfilePath()
	}
	s := &ProfileStore{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *ProfileStore) Path() string { return s.path }

func (s *ProfileStore) load() error {
	var pf ProfileFile
	raw, err := os.ReadFile(s.path)
	if err == nil {
		if err := json.Unmarshal(raw, &pf); err != nil {
			return fmt.Errorf("解析配置文件失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(pf.Profiles) == 0 {
		pf.Profiles = []SavedProfile{{ID: "default", Name: "默认配置 (Keil 直连)", Config: DefaultBridgeConfig()}}
		pf.ActiveID = "default"
	}
	for i := range pf.Profiles {
		p := &pf.Profiles[i]
		if p.InviteEnc != "" {
			p.Config.Invite = decryptStored(p.InviteEnc)
			p.Config.HasInvite = true
		}
		if p.PairKeyEnc != "" {
			p.Config.PairKey = decryptStored(p.PairKeyEnc)
			p.Config.HasPairKey = true
		}
		p.Config.Normalize()
	}
	if pf.Theme == "" {
		pf.Theme = "dark"
	}
	s.data = pf
	return nil
}

// An encrypted field without usable plaintext stays opaque until replaced or cleared.
func decryptStored(enc string) string {
	plain, err := unprotectSecret(enc)
	if err != nil {
		return ""
	}
	return plain
}

func (s *ProfileStore) saveLocked(next ProfileFile) error {
	disk := next
	disk.Profiles = slices.Clone(next.Profiles)
	for i := range disk.Profiles {
		p := &disk.Profiles[i]
		p.Config.Normalize()
		if p.Config.Invite != "" && p.InviteEnc == "" {
			var err error
			p.InviteEnc, err = protectSecret(p.Config.Invite)
			if err != nil {
				return err
			}
		}
		if p.Config.PairKey != "" && p.PairKeyEnc == "" {
			var err error
			p.PairKeyEnc, err = protectSecret(p.Config.PairKey)
			if err != nil {
				return err
			}
		}
		p.Config.Invite = ""
		p.Config.PairKey = ""
		p.Config.HasInvite = p.InviteEnc != ""
		p.Config.HasPairKey = p.PairKeyEnc != ""
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	body, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	for i, p := range next.Profiles {
		disk.Profiles[i].Config.Invite = p.Config.Invite
		disk.Profiles[i].Config.PairKey = p.Config.PairKey
	}
	s.data = disk
	return nil
}

type PublicProfile struct {
	ID                string       `json:"id"`
	Name              string       `json:"name"`
	Config            BridgeConfig `json:"config"`
	HasInvite         bool         `json:"hasInvite"`
	HasPairKey        bool         `json:"hasPairKey"`
	InviteUnreadable  bool         `json:"inviteUnreadable,omitempty"`
	PairKeyUnreadable bool         `json:"pairKeyUnreadable,omitempty"`
}

type PublicProfileState struct {
	ActiveID   string          `json:"activeId"`
	Theme      string          `json:"theme"`
	ConfigPath string          `json:"configPath"`
	Profiles   []PublicProfile `json:"profiles"`
}

func (s *ProfileStore) Snapshot() PublicProfileState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotLocked()
}

func (s *ProfileStore) profile(profileID string) SavedProfile {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.data.Profiles {
		if p.ID == profileID {
			return p
		}
	}
	return SavedProfile{}
}

func (p SavedProfile) inviteUnreadable() bool {
	return p.InviteEnc != "" && p.Config.Invite == ""
}

func (p SavedProfile) pairKeyUnreadable() bool {
	return p.PairKeyEnc != "" && p.Config.PairKey == ""
}

func (s *ProfileStore) ResolveInvite(profileID, supplied string) string {
	if supplied = strings.TrimSpace(supplied); supplied != "" {
		return supplied
	}
	plain, _ := s.GetInvite(profileID)
	return plain
}

func (s *ProfileStore) GetInvite(profileID string) (string, bool) {
	plain := s.profile(profileID).Config.Invite
	return plain, plain != ""
}

func (s *ProfileStore) ResolvePairKey(profileID, supplied string) string {
	supplied = normalizePairKey(supplied)
	if supplied != "" {
		return supplied
	}
	plain, _ := s.GetPairKey(profileID)
	return plain
}

func (s *ProfileStore) GetPairKey(profileID string) (string, bool) {
	plain := s.profile(profileID).Config.PairKey
	return plain, plain != ""
}

func (s *ProfileStore) Upsert(id, name string, cfg BridgeConfig, clearInvite bool, setActive bool) (PublicProfileState, error) {
	return s.UpsertWithSecrets(id, name, cfg, clearInvite, false, setActive)
}

func (s *ProfileStore) UpsertWithSecrets(id, name string, cfg BridgeConfig, clearInvite, clearPairKey, setActive bool) (PublicProfileState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id = strings.TrimSpace(id)
	name = strings.TrimSpace(name)
	if id == "" {
		return PublicProfileState{}, errors.New("配置 ID 不能为空")
	}
	if name == "" {
		name = id
	}
	cfg.Normalize()
	if err := validatePairKey(cfg.PairKey); err != nil {
		return PublicProfileState{}, err
	}
	if cfg.Attach {
		if err := cfg.validateListen(); err != nil {
			return PublicProfileState{}, err
		}
	}

	next := s.data
	next.Profiles = slices.Clone(s.data.Profiles)
	idx := slices.IndexFunc(next.Profiles, func(p SavedProfile) bool { return p.ID == id })
	if idx < 0 {
		idx = len(next.Profiles)
		next.Profiles = append(next.Profiles, SavedProfile{ID: id})
	}
	p := &next.Profiles[idx]
	if cfg.Invite == "" && !clearInvite {
		cfg.Invite = p.Config.Invite
	} else {
		p.InviteEnc = ""
	}
	if cfg.PairKey == "" && !clearPairKey {
		cfg.PairKey = p.Config.PairKey
	} else {
		p.PairKeyEnc = ""
	}
	cfg.HasInvite = cfg.Invite != "" || p.InviteEnc != ""
	cfg.HasPairKey = cfg.PairKey != "" || p.PairKeyEnc != ""
	p.Name, p.Config = name, cfg
	if setActive || next.ActiveID == "" {
		next.ActiveID = id
	}
	if err := s.saveLocked(next); err != nil {
		return PublicProfileState{}, err
	}
	return s.snapshotLocked(), nil
}

func (s *ProfileStore) Delete(id string) (PublicProfileState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.data.Profiles) <= 1 {
		return PublicProfileState{}, errors.New("至少保留一个配置方案")
	}
	kept := make([]SavedProfile, 0, len(s.data.Profiles))
	for _, p := range s.data.Profiles {
		if p.ID != id {
			kept = append(kept, p)
		}
	}
	if len(kept) == len(s.data.Profiles) {
		return PublicProfileState{}, errors.New("未找到指定配置")
	}
	next := s.data
	next.Profiles = kept
	if next.ActiveID == id {
		next.ActiveID = kept[0].ID
	}
	if err := s.saveLocked(next); err != nil {
		return PublicProfileState{}, err
	}
	return s.snapshotLocked(), nil
}

func (s *ProfileStore) SetActiveAndTheme(activeID, theme string) (PublicProfileState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data
	if activeID != "" {
		for _, p := range next.Profiles {
			if p.ID == activeID {
				next.ActiveID = activeID
				break
			}
		}
	}
	if theme == "dark" || theme == "light" {
		next.Theme = theme
	}
	if err := s.saveLocked(next); err != nil {
		return PublicProfileState{}, err
	}
	return s.snapshotLocked(), nil
}

func (s *ProfileStore) snapshotLocked() PublicProfileState {
	out := PublicProfileState{
		ActiveID:   s.data.ActiveID,
		Theme:      s.data.Theme,
		ConfigPath: s.path,
		Profiles:   make([]PublicProfile, len(s.data.Profiles)),
	}
	for i, p := range s.data.Profiles {
		cfg := p.Config
		hasInv := cfg.Invite != "" || p.InviteEnc != ""
		hasPK := cfg.PairKey != "" || p.PairKeyEnc != ""
		cfg.Invite = ""
		cfg.PairKey = ""
		cfg.HasInvite = hasInv
		cfg.HasPairKey = hasPK
		out.Profiles[i] = PublicProfile{
			ID:                p.ID,
			Name:              p.Name,
			Config:            cfg,
			HasInvite:         hasInv,
			HasPairKey:        hasPK,
			InviteUnreadable:  p.inviteUnreadable(),
			PairKeyUnreadable: p.pairKeyUnreadable(),
		}
	}
	return out
}
