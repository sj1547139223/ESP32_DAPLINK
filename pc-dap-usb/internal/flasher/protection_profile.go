package flasher

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

// ProtectionProfile defines a declarative external JSON read/write protection profile
// stored under <algoDir>/protections/*.json.
// Supports two modes inspired by H7-TOOL & CMSIS-DAP custom algorithms:
//  1. "registers": declarative register read + write/rmw/wait step sequences
//  2. "opt_flm":   binds a custom/self-made *_OPT.FLM algorithm with preset Level 0 / Level 1 hex bytes
type ProtectionProfile struct {
	ID              string                   `json:"id"`
	Name            string                   `json:"name"`
	Vendor          string                   `json:"vendor,omitempty"`
	Mode            string                   `json:"mode"` // "registers" | "opt_flm"
	OverrideBuiltin bool                     `json:"overrideBuiltin,omitempty"`
	Notice          string                   `json:"notice,omitempty"`
	Match           ProtectionProfileMatch   `json:"match"`
	Read            *ProtectionProfileRead   `json:"read,omitempty"`
	Level0Steps     []ProtectionRegStep      `json:"level0Steps,omitempty"`
	Level1Steps     []ProtectionRegStep      `json:"level1Steps,omitempty"`
	WRPNoneSteps    []ProtectionRegStep      `json:"wrpNoneSteps,omitempty"`
	WRPAllSteps     []ProtectionRegStep      `json:"wrpAllSteps,omitempty"`
	ForbiddenValues []string                 `json:"forbiddenValues,omitempty"` // Hex values blocked from ever being written (e.g. "0xCC", "0xFFFF33CC")
	OptFLM          *ProtectionProfileOptFLM `json:"optFlm,omitempty"`
	FilePath        string                   `json:"filePath,omitempty"`
}

// ProtectionProfileMatch specifies which connected or selected MCUs activate a JSON profile.
type ProtectionProfileMatch struct {
	ChipNames []string `json:"chipNames,omitempty"`
	Families  []string `json:"families,omitempty"`
	Vendors   []string `json:"vendors,omitempty"`
	OBKinds   []string `json:"obKinds,omitempty"`
}

// ProtectionProfileRead describes how to read live RDP / WRP register state safely over SWD.
type ProtectionProfileRead struct {
	PrepSteps    []ProtectionRegStep `json:"prepSteps,omitempty"`
	RDPReg       string              `json:"rdpReg,omitempty"`
	RDPShift     uint32              `json:"rdpShift,omitempty"`
	RDPMask      string              `json:"rdpMask,omitempty"`
	Level0Value  string              `json:"level0Value,omitempty"`
	Level1Value  string              `json:"level1Value,omitempty"`
	Level2Value  string              `json:"level2Value,omitempty"`
	WRPReg       string              `json:"wrpReg,omitempty"`
	WRPActiveLow bool                `json:"wrpActiveLow,omitempty"`
	WRPValidMask string              `json:"wrpValidMask,omitempty"`
}

// ProtectionRegStep represents one atomic SWD register operation inside a declarative profile.
type ProtectionRegStep struct {
	Op        string `json:"op"`                  // "write32" | "write16" | "rmw32" | "wait_clear" | "wait_set" | "sleep_ms" | "reset" | "reconnect"
	Addr      string `json:"addr,omitempty"`      // Hex address, e.g. "0x40022004"
	Value     string `json:"value,omitempty"`     // Hex value for write32/write16/rmw32
	ClearMask string `json:"clearMask,omitempty"` // Hex clear mask for rmw32
	SetMask   string `json:"setMask,omitempty"`   // Hex set mask for rmw32
	Mask      string `json:"mask,omitempty"`      // Hex bitmask for wait_clear/wait_set
	TimeoutMS int    `json:"timeoutMs,omitempty"` // Poll timeout (ms, capped at 15000ms)
	DelayMS   int    `json:"delayMs,omitempty"`   // Sleep duration (ms, capped at 5000ms)
	IgnoreErr bool   `json:"ignoreErr,omitempty"` // Allow transient SWD drop on self-resetting trigger registers
}

// ProtectionProfileOptFLM binds a local/self-made *_OPT.FLM algorithm to one-click Level 0 / Level 1 payloads.
type ProtectionProfileOptFLM struct {
	AlgoFileName string `json:"algoFileName"`
	Level0Hex    string `json:"level0Hex,omitempty"`
	Level1Hex    string `json:"level1Hex,omitempty"`
	RAMBase      string `json:"ramBase,omitempty"`
	RAMSize      uint32 `json:"ramSize,omitempty"`
}

// ProtectionProfileDir returns the directory storing user-defined declarative protection JSON profiles.
func ProtectionProfileDir(algoDir string) string {
	base := strings.TrimSpace(algoDir)
	if base == "" {
		base = flashalgo.DefaultAlgoDir()
	}
	return filepath.Join(base, "protections")
}

// LoadProtectionProfiles loads all valid *.json protection profiles from dir.
// Missing directories return an empty slice with nil error.
func LoadProtectionProfiles(dir string) ([]ProtectionProfile, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []ProtectionProfile
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(strings.ToLower(ent.Name()), ".json") {
			continue
		}
		full := filepath.Join(dir, ent.Name())
		raw, rerr := os.ReadFile(full)
		if rerr != nil {
			continue
		}
		var p ProtectionProfile
		if jerr := json.Unmarshal(raw, &p); jerr != nil {
			continue
		}
		if err := ValidateProtectionProfile(&p); err != nil {
			continue
		}
		p.FilePath = full
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].ID) < strings.ToLower(out[j].ID)
	})
	return out, nil
}

// ValidateProtectionProfile verifies profile syntax, step limits, and permanent-lockout safety rules.
func ValidateProtectionProfile(p *ProtectionProfile) error {
	if p == nil {
		return errors.New("保护配置为空")
	}
	p.ID = strings.TrimSpace(p.ID)
	p.Name = strings.TrimSpace(p.Name)
	p.Mode = strings.ToLower(strings.TrimSpace(p.Mode))
	if p.ID == "" {
		return errors.New("保护配置缺少 id 字段")
	}
	if strings.ContainsAny(p.ID, `/\:*?"<>|`) || strings.Contains(p.ID, "..") {
		return fmt.Errorf("保护配置 id %q 包含非法路径字符", p.ID)
	}
	if p.Name == "" {
		p.Name = p.ID
	}
	if p.Mode != "registers" && p.Mode != "opt_flm" {
		return fmt.Errorf("不支持的保护配置模式 %q（仅支持 registers 或 opt_flm）", p.Mode)
	}
	if len(p.Match.ChipNames) == 0 && len(p.Match.Families) == 0 && len(p.Match.Vendors) == 0 && len(p.Match.OBKinds) == 0 {
		return errors.New("保护配置 match 至少需要指定一个匹配条件 (chipNames/families/vendors/obKinds)")
	}
	forbidden, err := parseForbiddenSet(p.ForbiddenValues)
	if err != nil {
		return err
	}
	validateSteps := func(label string, steps []ProtectionRegStep) error {
		if len(steps) > 64 {
			return fmt.Errorf("保护配置 %s 步骤数 (%d) 超过上限 64", label, len(steps))
		}
		for i, st := range steps {
			op := strings.ToLower(strings.TrimSpace(st.Op))
			switch op {
			case "write32", "write16":
				if _, err := parseHexU32(st.Addr); err != nil {
					return fmt.Errorf("%s[%d] addr 无效: %w", label, i, err)
				}
				v, err := parseHexU32(st.Value)
				if err != nil {
					return fmt.Errorf("%s[%d] value 无效: %w", label, i, err)
				}
				if err := checkStepValueSafe(v, op == "write16", forbidden); err != nil {
					return fmt.Errorf("%s[%d]: %w", label, i, err)
				}
			case "rmw32":
				if _, err := parseHexU32(st.Addr); err != nil {
					return fmt.Errorf("%s[%d] addr 无效: %w", label, i, err)
				}
				if st.ClearMask != "" {
					if _, err := parseHexU32(st.ClearMask); err != nil {
						return fmt.Errorf("%s[%d] clearMask 无效: %w", label, i, err)
					}
				}
				if st.SetMask != "" {
					v, err := parseHexU32(st.SetMask)
					if err != nil {
						return fmt.Errorf("%s[%d] setMask 无效: %w", label, i, err)
					}
					if err := checkStepValueSafe(v, false, forbidden); err != nil {
						return fmt.Errorf("%s[%d]: %w", label, i, err)
					}
				}
			case "wait_clear", "wait_set":
				if _, err := parseHexU32(st.Addr); err != nil {
					return fmt.Errorf("%s[%d] addr 无效: %w", label, i, err)
				}
				if _, err := parseHexU32(st.Mask); err != nil {
					return fmt.Errorf("%s[%d] mask 无效: %w", label, i, err)
				}
			case "sleep_ms", "reset", "reconnect":
			default:
				return fmt.Errorf("%s[%d] 不支持的操作 %q", label, i, st.Op)
			}
		}
		return nil
	}
	if p.Read != nil {
		if err := validateSteps("read.prepSteps", p.Read.PrepSteps); err != nil {
			return err
		}
	}
	if err := validateSteps("level0Steps", p.Level0Steps); err != nil {
		return err
	}
	if err := validateSteps("level1Steps", p.Level1Steps); err != nil {
		return err
	}
	if err := validateSteps("wrpNoneSteps", p.WRPNoneSteps); err != nil {
		return err
	}
	if err := validateSteps("wrpAllSteps", p.WRPAllSteps); err != nil {
		return err
	}
	if p.Mode == "opt_flm" {
		if p.OptFLM == nil || strings.TrimSpace(p.OptFLM.AlgoFileName) == "" {
			return errors.New("opt_flm 模式必须提供 optFlm.algoFileName")
		}
		for _, pair := range []struct {
			label string
			raw   string
		}{{"level0Hex", p.OptFLM.Level0Hex}, {"level1Hex", p.OptFLM.Level1Hex}} {
			if strings.TrimSpace(pair.raw) == "" {
				continue
			}
			b, herr := decodeProfileHex(pair.raw)
			if herr != nil {
				return fmt.Errorf("optFlm.%s 格式无效: %w", pair.label, herr)
			}
			if serr := CheckRawOptionBytesSafe(b, p.OptFLM.AlgoFileName); serr != nil {
				return serr
			}
		}
	}
	return nil
}

// SaveProtectionProfile validates and persists a custom JSON protection profile into dir/<id>.json.
func SaveProtectionProfile(dir string, rawJSON []byte) (ProtectionProfile, error) {
	var p ProtectionProfile
	if err := json.Unmarshal(rawJSON, &p); err != nil {
		return ProtectionProfile{}, fmt.Errorf("解析保护配置 JSON 失败: %w", err)
	}
	if err := ValidateProtectionProfile(&p); err != nil {
		return ProtectionProfile{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ProtectionProfile{}, err
	}
	p.FilePath = ""
	out, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return ProtectionProfile{}, err
	}
	dst := filepath.Join(dir, p.ID+".json")
	if err := os.WriteFile(dst, out, 0o644); err != nil {
		return ProtectionProfile{}, err
	}
	p.FilePath = dst
	return p, nil
}

// DeleteProtectionProfile removes a saved custom JSON protection profile by ID.
func DeleteProtectionProfile(dir, id string) error {
	clean := strings.TrimSpace(id)
	if clean == "" || strings.ContainsAny(clean, `/\:*?"<>|`) || strings.Contains(clean, "..") {
		return fmt.Errorf("无效的保护配置 ID %q", id)
	}
	dst := filepath.Join(dir, clean+".json")
	if err := os.Remove(dst); err != nil {
		return fmt.Errorf("删除保护配置 %q 失败: %w", clean, err)
	}
	return nil
}

// MatchProtectionProfile selects the first matching profile for a target MCU.
func MatchProtectionProfile(profiles []ProtectionProfile, chip dap.TargetChipInfo) *ProtectionProfile {
	nameLow := strings.ToLower(strings.TrimSpace(chip.Name))
	famLow := strings.ToLower(strings.TrimSpace(chip.Family))
	venLow := strings.ToLower(strings.TrimSpace(chip.Vendor))
	obLow := strings.ToLower(strings.TrimSpace(string(chip.OBKind)))

	matchAny := func(hay string, pats []string) bool {
		if len(pats) == 0 || hay == "" {
			return false
		}
		for _, p := range pats {
			pl := strings.ToLower(strings.TrimSpace(p))
			if pl != "" && (hay == pl || strings.Contains(hay, pl)) {
				return true
			}
		}
		return false
	}

	for i := range profiles {
		p := &profiles[i]
		m := p.Match
		if matchAny(nameLow, m.ChipNames) ||
			matchAny(famLow, m.Families) ||
			matchAny(venLow, m.Vendors) ||
			matchAny(obLow, m.OBKinds) {
			cp := *p
			return &cp
		}
	}
	return nil
}

func parseHexU32(s string) (uint32, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 0, 32)
	if err != nil {
		return 0, err
	}
	return uint32(v), nil
}

func decodeProfileHex(s string) ([]byte, error) {
	clean := strings.NewReplacer(" ", "", "0x", "", "0X", "", ",", "", "\r", "", "\n", "").Replace(strings.TrimSpace(s))
	if clean == "" {
		return nil, errors.New("十六进制内容为空")
	}
	return hex.DecodeString(clean)
}

func parseForbiddenSet(vals []string) (map[uint32]bool, error) {
	out := map[uint32]bool{
		0x000000CC: true, // Standard STM32/AT32/HK32/N32 RDP Level 2 byte
		0x000033CC: true, // Complementary Level 2 halfword
		0xFFFF33CC: true, // N32 L2_RDP_Key
	}
	for _, s := range vals {
		if strings.TrimSpace(s) == "" {
			continue
		}
		v, err := parseHexU32(s)
		if err != nil {
			return nil, fmt.Errorf("forbiddenValues 中存在无效数值 %q: %w", s, err)
		}
		out[v] = true
	}
	return out, nil
}

func checkStepValueSafe(val uint32, is16 bool, forbidden map[uint32]bool) error {
	if forbidden[val] {
		return fmt.Errorf("安全拦截：保护步骤试图写入受禁的永久锁死值 0x%X", val)
	}
	if is16 && ((val&0xFF) == 0xCC || val == 0x33CC) {
		return fmt.Errorf("安全拦截：16 位选项字节写入值 0x%04X 包含 Level 2 永久锁死码 0xCC", val)
	}
	return nil
}

func execProfileSteps(ctx context.Context, swd *dap.Client, steps []ProtectionRegStep, forbidden map[uint32]bool) error {
	for idx, st := range steps {
		if err := ctx.Err(); err != nil {
			return err
		}
		op := strings.ToLower(strings.TrimSpace(st.Op))
		switch op {
		case "write32":
			addr, _ := parseHexU32(st.Addr)
			val, _ := parseHexU32(st.Value)
			if err := checkStepValueSafe(val, false, forbidden); err != nil {
				return err
			}
			if err := swd.WriteMem32(ctx, addr, val); err != nil {
				if st.IgnoreErr {
					swd.ClearStickyErrors(ctx)
					continue
				}
				return fmt.Errorf("步骤 %d write32(0x%08X=0x%08X) 失败: %w", idx, addr, val, err)
			}
		case "write16":
			addr, _ := parseHexU32(st.Addr)
			val, _ := parseHexU32(st.Value)
			if err := checkStepValueSafe(val, true, forbidden); err != nil {
				return err
			}
			if err := swd.WriteMem16(ctx, addr, uint16(val)); err != nil {
				if st.IgnoreErr {
					swd.ClearStickyErrors(ctx)
					continue
				}
				return fmt.Errorf("步骤 %d write16(0x%08X=0x%04X) 失败: %w", idx, addr, uint16(val), err)
			}
		case "rmw32":
			addr, _ := parseHexU32(st.Addr)
			cur, err := swd.ReadMem32(ctx, addr)
			if err != nil {
				return fmt.Errorf("步骤 %d rmw32 读取 0x%08X 失败: %w", idx, addr, err)
			}
			var clr, set uint32
			if st.ClearMask != "" {
				clr, _ = parseHexU32(st.ClearMask)
			}
			if st.SetMask != "" {
				set, _ = parseHexU32(st.SetMask)
			}
			next := (cur &^ clr) | set
			if err := checkStepValueSafe(next, false, forbidden); err != nil {
				return err
			}
			if err := swd.WriteMem32(ctx, addr, next); err != nil {
				if st.IgnoreErr {
					swd.ClearStickyErrors(ctx)
					continue
				}
				return fmt.Errorf("步骤 %d rmw32 写入 0x%08X=0x%08X 失败: %w", idx, addr, next, err)
			}
		case "wait_clear", "wait_set":
			addr, _ := parseHexU32(st.Addr)
			mask, _ := parseHexU32(st.Mask)
			tmo := st.TimeoutMS
			if tmo <= 0 {
				tmo = 3000
			}
			if tmo > 15000 {
				tmo = 15000
			}
			dl := time.Now().Add(time.Duration(tmo) * time.Millisecond)
			matched := false
			var last uint32
			for time.Now().Before(dl) {
				v, err := swd.ReadMem32(ctx, addr)
				if err != nil {
					if st.IgnoreErr {
						swd.ClearStickyErrors(ctx)
						time.Sleep(10 * time.Millisecond)
						continue
					}
					return fmt.Errorf("步骤 %d %s 读取 0x%08X 失败: %w", idx, op, addr, err)
				}
				last = v
				if (op == "wait_clear" && (v&mask) == 0) || (op == "wait_set" && (v&mask) == mask) {
					matched = true
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			if !matched {
				return fmt.Errorf("步骤 %d %s 等待 0x%08X (mask=0x%08X) 超时 (最后值 0x%08X)", idx, op, addr, mask, last)
			}
		case "sleep_ms":
			d := st.DelayMS
			if d < 0 {
				d = 0
			}
			if d > 5000 {
				d = 5000
			}
			if d > 0 {
				time.Sleep(time.Duration(d) * time.Millisecond)
			}
		case "reset":
			_ = swd.ResetAndRun(ctx)
		case "reconnect":
			_, _ = swd.ConnectSWD(ctx, 1_000_000)
			_ = swd.Halt(ctx)
		}
	}
	return nil
}

// ReadProtectionWithProfile evaluates a matched declarative JSON protection profile against the connected target.
func ReadProtectionWithProfile(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, prof ProtectionProfile) (*ProtectionStatus, error) {
	forbidden, err := parseForbiddenSet(prof.ForbiddenValues)
	if err != nil {
		return nil, err
	}
	st := &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("自定义保护配置: %s (%s)", prof.Name, prof.Mode),
		WRPStyle:       "mask",
		MaxSectorIndex: 31,
		StartSector:    -1,
		EndSector:      -1,
		Notice:         prof.Notice,
		Registers:      map[string]string{},
	}
	if prof.Mode == "opt_flm" {
		st.WRPStyle = "flm"
	}
	if prof.Read == nil {
		st.RDPText = "未配置状态读取寄存器（可直接通过该自定义配置执行保护/解除）"
		st.WRPText = "未配置状态读取寄存器"
		return st, nil
	}
	if len(prof.Read.PrepSteps) > 0 {
		if err := execProfileSteps(ctx, swd, prof.Read.PrepSteps, forbidden); err != nil {
			return nil, fmt.Errorf("执行自定义配置 %s 前置步骤失败: %w", prof.Name, err)
		}
	}
	if prof.Read.RDPReg != "" {
		addr, err := parseHexU32(prof.Read.RDPReg)
		if err != nil {
			return nil, err
		}
		val, err := swd.ReadMem32(ctx, addr)
		if err != nil {
			return nil, fmt.Errorf("读取自定义配置 RDP 寄存器 0x%08X 失败: %w", addr, err)
		}
		mask := uint32(0xFFFFFFFF)
		if prof.Read.RDPMask != "" {
			if m, merr := parseHexU32(prof.Read.RDPMask); merr == nil {
				mask = m
			}
		}
		field := (val >> prof.Read.RDPShift) & mask
		st.Registers["PROFILE_RDP_REG"] = fmt.Sprintf("0x%08X (field=0x%X)", val, field)

		rdpLevel := 1
		if prof.Read.Level0Value != "" {
			if l0, e := parseHexU32(prof.Read.Level0Value); e == nil && field == l0 {
				rdpLevel = 0
			}
		}
		if prof.Read.Level2Value != "" {
			if l2, e := parseHexU32(prof.Read.Level2Value); e == nil && field == l2 {
				rdpLevel = 2
			}
		}
		if prof.Read.Level1Value != "" {
			if l1, e := parseHexU32(prof.Read.Level1Value); e == nil && field == l1 {
				rdpLevel = 1
			}
		}
		st.RDPLevel = rdpLevel
		st.RDPActive = rdpLevel > 0
		st.RDPText = formatRDPLevel(rdpLevel)
	} else {
		st.RDPText = "未配置读保护寄存器"
	}

	if prof.Read.WRPReg != "" {
		addr, err := parseHexU32(prof.Read.WRPReg)
		if err != nil {
			return nil, err
		}
		val, err := swd.ReadMem32(ctx, addr)
		if err != nil {
			return nil, fmt.Errorf("读取自定义配置 WRP 寄存器 0x%08X 失败: %w", addr, err)
		}
		validMask := uint32(0xFFFFFFFF)
		if prof.Read.WRPValidMask != "" {
			if m, merr := parseHexU32(prof.Read.WRPValidMask); merr == nil && m != 0 {
				validMask = m
			}
		}
		pm := val & validMask
		if prof.Read.WRPActiveLow {
			pm = (^val) & validMask
		}
		st.WRPActive = pm != 0
		st.ProtectMask = pm
		st.WRPText = formatMaskWRP(pm, validMask)
		st.Registers["PROFILE_WRP_REG"] = fmt.Sprintf("0x%08X", val)
	} else {
		st.WRPText = "未配置写保护寄存器"
	}
	return st, nil
}

// ApplyProtectionWithProfile executes a matched declarative JSON protection profile (registers or opt_flm mode).
func ApplyProtectionWithProfile(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	patch ProtectionPatch,
	prof ProtectionProfile,
	store *flashalgo.AlgoStore,
) (*ProtectionStatus, error) {
	if err := ValidateProtectionProfile(&prof); err != nil {
		return nil, err
	}
	forbidden, err := parseForbiddenSet(prof.ForbiddenValues)
	if err != nil {
		return nil, err
	}

	// Safety check: refuse modifying a chip already at Level 2.
	if prof.Read != nil && prof.Read.RDPReg != "" {
		if cur, rerr := ReadProtectionWithProfile(ctx, swd, chip, prof); rerr == nil && cur.RDPLevel == 2 {
			return nil, fmt.Errorf("目标芯片当前处于 Level 2 永久锁定状态 (%s)，已拒绝修改", prof.Name)
		}
	}

	if prof.Mode == "opt_flm" {
		if store == nil {
			return nil, fmt.Errorf("自定义配置 %s 需要本地算法库以加载 %s", prof.Name, prof.OptFLM.AlgoFileName)
		}
		ca, ok := store.Get(prof.OptFLM.AlgoFileName)
		if !ok {
			return nil, fmt.Errorf("自定义配置 %s 引用的算法 %q 未在本地算法库中找到，请先导入该 .FLM 文件", prof.Name, prof.OptFLM.AlgoFileName)
		}
		pf, err := flashalgo.ParseFLMFile(ca.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("解析自定义配置算法 %s 失败: %w", ca.FileName, err)
		}
		var hexPayload string
		switch patch.RDP {
		case RDPModeLevel0:
			hexPayload = prof.OptFLM.Level0Hex
		case RDPModeLevel1:
			hexPayload = prof.OptFLM.Level1Hex
		default:
			return nil, fmt.Errorf("自定义 opt_flm 配置 %s 仅支持指定读保护 Level 0 或 Level 1", prof.Name)
		}
		rawBytes, err := decodeProfileHex(hexPayload)
		if err != nil {
			return nil, fmt.Errorf("自定义配置 %s 缺少对应的选项字节十六进制数据: %w", prof.Name, err)
		}
		if err := CheckRawOptionBytesSafe(rawBytes, ca.FileName); err != nil {
			return nil, err
		}
		optPatch := patch
		optPatch.OptionFLM = pf
		optPatch.OptionBytes = rawBytes
		optPatch.RAMBase = ca.RAMStart
		optPatch.RAMSize = ca.RAMSize
		if prof.OptFLM.RAMBase != "" {
			if rb, e := parseHexU32(prof.OptFLM.RAMBase); e == nil && rb != 0 {
				optPatch.RAMBase = rb
			}
		}
		if prof.OptFLM.RAMSize >= 2048 {
			optPatch.RAMSize = prof.OptFLM.RAMSize
		}
		st, err := applyProtViaOptionFLM(ctx, swd, chip, pf, optPatch)
		if err != nil {
			return nil, err
		}
		if prof.Read != nil {
			if live, lerr := ReadProtectionWithProfile(ctx, swd, chip, prof); lerr == nil {
				return live, nil
			}
		}
		return st, nil
	}

	// Mode == "registers"
	executed := false
	switch patch.WRP {
	case WRPModeNone:
		if len(prof.WRPNoneSteps) == 0 {
			return nil, fmt.Errorf("自定义配置 %s 未定义 wrpNoneSteps", prof.Name)
		}
		if err := execProfileSteps(ctx, swd, prof.WRPNoneSteps, forbidden); err != nil {
			return nil, err
		}
		executed = true
	case WRPModeAll:
		if len(prof.WRPAllSteps) == 0 {
			return nil, fmt.Errorf("自定义配置 %s 未定义 wrpAllSteps", prof.Name)
		}
		if err := execProfileSteps(ctx, swd, prof.WRPAllSteps, forbidden); err != nil {
			return nil, err
		}
		executed = true
	case WRPModeRange, WRPModeMask:
		return nil, fmt.Errorf("自定义寄存器配置 %s 仅支持全片写保护 (all) 或解除写保护 (none)", prof.Name)
	}

	switch patch.RDP {
	case RDPModeLevel0:
		if len(prof.Level0Steps) == 0 {
			return nil, fmt.Errorf("自定义配置 %s 未定义 level0Steps", prof.Name)
		}
		if err := execProfileSteps(ctx, swd, prof.Level0Steps, forbidden); err != nil {
			return nil, err
		}
		executed = true
	case RDPModeLevel1:
		if len(prof.Level1Steps) == 0 {
			return nil, fmt.Errorf("自定义配置 %s 未定义 level1Steps", prof.Name)
		}
		if err := execProfileSteps(ctx, swd, prof.Level1Steps, forbidden); err != nil {
			return nil, err
		}
		executed = true
	}
	if !executed {
		return ReadProtectionWithProfile(ctx, swd, chip, prof)
	}

	time.Sleep(50 * time.Millisecond)
	_, _ = swd.ConnectSWD(ctx, 1_000_000)
	return ReadProtectionWithProfile(ctx, swd, chip, prof)
}
