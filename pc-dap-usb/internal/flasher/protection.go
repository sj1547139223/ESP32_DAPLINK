package flasher

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

// writeReg writes a 32-bit peripheral register and returns a descriptive error on SWD failure.
func writeReg(ctx context.Context, swd *dap.Client, name string, addr, val uint32) error {
	if err := swd.WriteMem32(ctx, addr, val); err != nil {
		return fmt.Errorf("写入寄存器 %s (0x%08X=0x%08X) 失败: %w", name, addr, val, err)
	}
	return nil
}

// waitFlashStatus polls a status register until (sr & bsyMask) == 0, checks hardware error bits,
// optionally clears EOP/error flags, and returns an explicit error on SWD failure, HW error, or timeout.
func waitFlashStatus(
	ctx context.Context,
	swd *dap.Client,
	name string,
	srAddr, bsyMask, errMask, clearErrMask, eopMask uint32,
	timeout time.Duration,
) error {
	dl := time.Now().Add(timeout)
	var lastSR uint32
	for time.Now().Before(dl) {
		if err := ctx.Err(); err != nil {
			return err
		}
		sr, err := swd.ReadMem32(ctx, srAddr)
		if err != nil {
			return fmt.Errorf("读取 %s 状态寄存器 (0x%08X) 失败: %w", name, srAddr, err)
		}
		lastSR = sr
		if (sr & bsyMask) == 0 {
			if errMask != 0 && (sr&errMask) != 0 {
				if clearErrMask != 0 {
					_ = swd.WriteMem32(context.Background(), srAddr, clearErrMask)
				}
				return fmt.Errorf("%s 操作报错 (SR=0x%08X，请检查写保护或选项字节状态)", name, sr)
			}
			if eopMask != 0 && (sr&eopMask) != 0 {
				_ = swd.WriteMem32(ctx, srAddr, eopMask)
			}
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return fmt.Errorf("等待 %s 完成超时 (最后状态 SR=0x%08X)", name, lastSR)
}

// ChipPresetToTargetOverride converts a catalog ChipPreset into a TargetChipInfo override shared by CLI and GUI.
func ChipPresetToTargetOverride(p flashalgo.ChipPreset) *dap.TargetChipInfo {
	return &dap.TargetChipInfo{
		Vendor:       p.Vendor,
		Family:       p.Series,
		Name:         p.Name,
		CoreName:     p.Core,
		FlashBase:    p.FlashBase,
		FlashSizeKB:  p.FlashSizeKB,
		RAMBase:      p.RAMBase,
		RAMSize:      p.RAMSize,
		OBKind:       dap.OptionByteKind(p.OBKind),
		AlgoKeywords: p.AlgoKeywords,
	}
}

// ParseProtectionStrings parses CLI/GUI text RDP & WRP specs (e.g. rdp="level1", wrp="range:0-3" / "mask:0x0F")
// into a validated ProtectionPatch.
func ParseProtectionStrings(rdpStr, wrpStr string) (ProtectionPatch, error) {
	patch := ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeKeep}
	switch strings.ToLower(strings.TrimSpace(rdpStr)) {
	case "", "keep":
		patch.RDP = RDPModeKeep
	case "0", "off", "level0", "unlock", "none":
		patch.RDP = RDPModeLevel0
	case "1", "on", "level1", "lock":
		patch.RDP = RDPModeLevel1
	case "2", "level2", "3", "level3":
		return patch, errors.New("安全拦截：已禁止开启 RDP Level 2 / Level 3（会永久熔断或禁用 SWD 接口导致芯片无法调试或烧录）")
	default:
		return patch, fmt.Errorf("不支持的读保护参数 %q（可选: keep / level0 / level1）", rdpStr)
	}

	w := strings.ToLower(strings.TrimSpace(wrpStr))
	switch {
	case w == "" || w == "keep":
		patch.WRP = WRPModeKeep
	case w == "none" || w == "off" || w == "disable" || w == "unlock":
		patch.WRP = WRPModeNone
	case w == "all" || w == "full":
		patch.WRP = WRPModeAll
	case strings.HasPrefix(w, "range:") || strings.HasPrefix(w, "sectors:"):
		spec := w[strings.IndexByte(w, ':')+1:]
		parts := strings.Split(spec, "-")
		if len(parts) != 2 {
			return patch, fmt.Errorf("写保护范围格式无效 %q，应为 range:起始-结束 (如 range:0-3)", wrpStr)
		}
		s, err1 := strconv.ParseUint(strings.TrimSpace(parts[0]), 0, 32)
		e, err2 := strconv.ParseUint(strings.TrimSpace(parts[1]), 0, 32)
		if err1 != nil || err2 != nil {
			return patch, fmt.Errorf("解析写保护范围 %q 失败", wrpStr)
		}
		patch.WRP = WRPModeRange
		patch.StartSector = uint32(s)
		patch.EndSector = uint32(e)
	case strings.HasPrefix(w, "mask:") || strings.HasPrefix(w, "0x"):
		spec := strings.TrimPrefix(w, "mask:")
		v, err := strconv.ParseUint(strings.TrimSpace(spec), 0, 32)
		if err != nil {
			return patch, fmt.Errorf("解析写保护掩码 %q 失败: %w", wrpStr, err)
		}
		patch.WRP = WRPModeMask
		patch.ProtectMask = uint32(v)
	default:
		return patch, fmt.Errorf("不支持的写保护参数 %q（可选: keep / none / all / range:A-B / mask:0xHEX）", wrpStr)
	}
	return patch, nil
}

// CheckRawOptionBytesSafe blocks accidental programming of RDP Level 2 (0xCC) through raw Option-Byte hex writes.
func CheckRawOptionBytesSafe(optBytes []byte, algoName string) error {
	if len(optBytes) == 0 {
		return nil
	}
	// On STM32/GD32/APM32/PY32 Option Bytes, RDP lives at byte 0 (F0/F1/F3/G0/G4/L4/PY32) or byte 1 (F2/F4/F7/H7).
	// Strictly block 0xCC in either RDP position so raw Option-Byte writes can never permanently fuse Level 2!
	if optBytes[0] == 0xCC || (len(optBytes) > 1 && optBytes[1] == 0xCC) {
		return fmt.Errorf("安全拦截：自定义选项字节 (%s) 在 RDP 位置包含 0xCC（Level 2 永久锁死值），已禁止写入！", algoName)
	}
	return nil
}

// RDPMode specifies the requested Readout Protection transition.
type RDPMode string

const (
	RDPModeKeep   RDPMode = "keep"
	RDPModeLevel0 RDPMode = "level0" // Unprotected (if previously Level 1, triggers hardware mass erase!)
	RDPModeLevel1 RDPMode = "level1" // Read Protected (blocks debugger Flash readback; Level 2 0xCC is strictly forbidden)
)

// WRPMode specifies the requested Write Protection transition.
type WRPMode string

const (
	WRPModeKeep  WRPMode = "keep"
	WRPModeNone  WRPMode = "none"  // Remove all sector write protections
	WRPModeAll   WRPMode = "all"   // Write-protect entire Flash
	WRPModeRange WRPMode = "range" // Protect sector/page index range [StartSector..EndSector]
	WRPModeMask  WRPMode = "mask"  // Protect 32-bit sector-group bitmask (1 = protected, 0 = unprotected)
)

// ProtectionPatch describes desired changes to Read Protection (RDP) and/or Write Protection (WRP).
type ProtectionPatch struct {
	RDP         RDPMode `json:"rdp"`                   // "keep" | "level0" | "level1"
	WRP         WRPMode `json:"wrp"`                   // "keep" | "none" | "all" | "range" | "mask"
	StartSector uint32  `json:"startSector,omitempty"` // Inclusive start sector/page for WRP="range"
	EndSector   uint32  `json:"endSector,omitempty"`   // Inclusive end sector/page for WRP="range"
	ProtectMask uint32  `json:"protectMask,omitempty"` // Normalized mask (bit=1 -> protected) for WRP="mask"

	// Optional custom Option-Byte FLM raw programming for exotic MCUs:
	OptionFLM   *flashalgo.ParsedFLM `json:"-"`
	OptionBytes []byte               `json:"-"`
	RAMBase     uint32               `json:"ramBase,omitempty"`
	RAMSize     uint32               `json:"ramSize,omitempty"`
}

// ProtectionStatus reports the live Read Protection and Write Protection state of the connected MCU.
type ProtectionStatus struct {
	Supported      bool              `json:"supported"`
	Controller     string            `json:"controller"`
	WRPStyle       string            `json:"wrpStyle"` // "mask" | "range" | "flm"
	MaxSectorIndex uint32            `json:"maxSectorIndex"`
	RDPLevel       int               `json:"rdpLevel"` // 0, 1, 2
	RDPActive      bool              `json:"rdpActive"`
	RDPText        string            `json:"rdpText"`
	WRPActive      bool              `json:"wrpActive"`
	ProtectMask    uint32            `json:"protectMask"` // Normalized: bit i == 1 means group/sector i is protected
	StartSector    int               `json:"startSector"` // -1 when inactive or mask-based
	EndSector      int               `json:"endSector"`
	WRPText        string            `json:"wrpText"`
	Notice         string            `json:"notice,omitempty"`
	Mismatch       string            `json:"mismatch,omitempty"` // read-back after writing disagrees with the request
	Registers      map[string]string `json:"registers,omitempty"`
}

// ReadProtection queries the target MCU's Option-Byte controller registers safely (even when RDP Level 1 is active!).
func ReadProtection(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	return ReadProtectionWithProfiles(ctx, swd, chip, "")
}

// ReadProtectionWithProfiles queries the target MCU's protection state, checking external JSON profiles
// in profileDir when a matching profile overrides built-in logic or when the chip has no built-in driver.
func ReadProtectionWithProfiles(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, profileDir string) (*ProtectionStatus, error) {
	_ = swd.Halt(ctx)
	swd.ClearStickyErrors(ctx)

	var matchedProf *ProtectionProfile
	if strings.TrimSpace(profileDir) != "" {
		if profs, perr := LoadProtectionProfiles(profileDir); perr == nil && len(profs) > 0 {
			matchedProf = MatchProtectionProfile(profs, chip)
		}
	}
	if matchedProf != nil && (matchedProf.OverrideBuiltin || chip.OBKind == dap.OBKindNone || chip.OBKind == dap.OBKindAGM32) {
		return ReadProtectionWithProfile(ctx, swd, chip, *matchedProf)
	}

	switch chip.OBKind {
	case dap.OBKindSTM32F1:
		return readProtSTM32F1(ctx, swd, chip)
	case dap.OBKindSTM32F4:
		return readProtSTM32F4(ctx, swd, chip)
	case dap.OBKindSTM32G0, dap.OBKindSTM32G4:
		return readProtSTM32G0G4(ctx, swd, chip)
	case dap.OBKindSTM32WL:
		return readProtSTM32WL(ctx, swd, chip)
	case dap.OBKindSTM32L0:
		return readProtSTM32L0(ctx, swd, chip)
	case dap.OBKindSTM32U5:
		return readProtSTM32U5(ctx, swd, chip)
	case dap.OBKindSTM32H7:
		return readProtSTM32H7(ctx, swd, chip)
	case dap.OBKindPY32F0:
		return readProtPY32F0(ctx, swd)
	case dap.OBKindCW32:
		return readProtCW32(ctx, swd, chip)
	case dap.OBKindNRF52:
		return readProtNRF52(ctx, swd)
	case dap.OBKindAT32:
		return readProtAT32(ctx, swd, chip)
	case dap.OBKindN32:
		return readProtN32(ctx, swd, chip)
	case dap.OBKindHK32:
		return readProtHK32(ctx, swd, chip)
	case dap.OBKindMM32:
		return readProtMM32(ctx, swd, chip)
	case dap.OBKindHC32M4:
		return readProtHC32M4(ctx, swd, chip)
	case dap.OBKindHC32M0:
		return readProtHC32M0(ctx, swd, chip)
	case dap.OBKindAGM32:
		return readProtAGM32(ctx, swd, chip)
	default:
		return &ProtectionStatus{
			Supported:  false,
			Controller: "通用 ARM 芯片（支持拉取 *_OPT.FLM 或在 protections/ 目录添加 JSON 保护配置）",
			WRPStyle:   "flm",
			RDPText:    "需通过芯片专用选项字节算法或 JSON 保护配置读取",
			WRPText:    "需通过芯片专用选项字节算法或 JSON 保护配置读取",
		}, nil
	}
}

// optionWriteTimeout bounds an option-byte update once it has started.
const optionWriteTimeout = 90 * time.Second

// ApplyProtection modifies Read Protection (RDP) and/or Write Protection (WRP) on the connected MCU.
// Strictly blocks RDP Level 2 (0xCC) so SWD debug access can never be permanently bricked.
func ApplyProtection(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	patch ProtectionPatch,
	optFLM *flashalgo.ParsedFLM,
) (*ProtectionStatus, error) {
	return ApplyProtectionWithProfiles(ctx, swd, chip, patch, optFLM, nil, "")
}

// ApplyProtectionWithProfiles modifies Read/Write Protection using built-in verified drivers,
// an explicit *_OPT.FLM payload, or a matched external JSON protection profile from profileDir.
func ApplyProtectionWithProfiles(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	patch ProtectionPatch,
	optFLM *flashalgo.ParsedFLM,
	store *flashalgo.AlgoStore,
	profileDir string,
) (*ProtectionStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Aborting between option erase and program can leave the chip read-protected or
	// with blank option bytes, so a cancelled request must not stop a started write.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), optionWriteTimeout)
	defer cancel()

	if patch.OptionFLM != nil {
		optFLM = patch.OptionFLM
	}
	// Custom Option-Byte FLM raw write path for MCUs without built-in OBKind
	if optFLM != nil && len(patch.OptionBytes) > 0 {
		return applyProtViaOptionFLM(ctx, swd, chip, optFLM, patch)
	}

	_ = swd.ResetHalt(ctx)
	swd.ClearStickyErrors(ctx)

	if strings.TrimSpace(profileDir) != "" {
		if profs, perr := LoadProtectionProfiles(profileDir); perr == nil && len(profs) > 0 {
			if matched := MatchProtectionProfile(profs, chip); matched != nil &&
				(matched.OverrideBuiltin || chip.OBKind == dap.OBKindNone || chip.OBKind == dap.OBKindAGM32) {
				return ApplyProtectionWithProfile(ctx, swd, chip, patch, *matched, store)
			}
		}
	}

	switch chip.OBKind {
	case dap.OBKindSTM32F1:
		if err := applyProtSTM32F1(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32F4:
		if err := applyProtSTM32F4(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32G0, dap.OBKindSTM32G4:
		if err := applyProtSTM32G0G4(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32WL:
		if err := applyProtSTM32WL(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32L0:
		if err := applyProtSTM32L0(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32U5:
		if err := applyProtSTM32U5(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindSTM32H7:
		if err := applyProtSTM32H7(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindPY32F0:
		if err := applyProtPY32F0(ctx, swd, patch); err != nil {
			return nil, err
		}
	case dap.OBKindCW32:
		if err := applyProtCW32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindNRF52:
		if err := applyProtNRF52(ctx, swd, patch); err != nil {
			return nil, err
		}
	case dap.OBKindAT32:
		if err := applyProtAT32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindN32:
		if err := applyProtN32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindHK32:
		if err := applyProtHK32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindMM32:
		if err := applyProtMM32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindHC32M4:
		if err := applyProtHC32M4(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindHC32M0:
		if err := applyProtHC32M0(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	case dap.OBKindAGM32:
		if err := applyProtAGM32(ctx, swd, chip, patch); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("芯片 %s 未内置直接寄存器级选项字节驱动，请拉取该芯片的 *_OPT.FLM / *_OB.FLM 选项字节算法或在 protections/ 目录添加 JSON 保护配置", chip.Name)
	}

	// Re-connect SWD after Option-Byte reload / system reset and read back live status!
	noResetWRP := (chip.OBKind == dap.OBKindCW32 || chip.OBKind == dap.OBKindHC32M0 || chip.OBKind == dap.OBKindHC32M4) && patch.RDP == RDPModeKeep
	if !noResetWRP {
		time.Sleep(60 * time.Millisecond)
		_, _ = swd.ConnectSWD(ctx, 1_000_000)
	}
	st, err := ReadProtection(ctx, swd, chip)
	if err != nil {
		// On some STM32F1/AT32/N32/MM32 parts, transitioning RDP Level 0 <-> Level 1 requires a cold power-on reset (POR)
		return &ProtectionStatus{
			Supported:  false,
			Controller: string(chip.OBKind),
			RDPText:    "读取失败（选项字节已写入，但无法读回确认）",
			WRPText:    "读取失败",
			Notice:     "请给目标板断电重新上电 (POR) 后再读取保护状态确认结果。",
		}, nil
	}
	st.Mismatch = protectionMismatch(chip, patch, st)
	if chip.OBKind == dap.OBKindNRF52 && patch.RDP == RDPModeLevel1 {
		st.Notice = strings.TrimSpace(st.Notice + " 请给目标板断电重新上电（或拉复位引脚）使读保护生效。")
	}
	if (chip.OBKind == dap.OBKindSTM32F1 || chip.OBKind == dap.OBKindSTM32L0 ||
		chip.OBKind == dap.OBKindAT32 || chip.OBKind == dap.OBKindN32 ||
		chip.OBKind == dap.OBKindMM32 || chip.OBKind == dap.OBKindHK32) &&
		(patch.RDP == RDPModeLevel0 || patch.RDP == RDPModeLevel1) {
		st.Notice = strings.TrimSpace(st.Notice + " 修改读保护级别后请给目标板断电重新上电一次使其彻底生效。")
	}
	return st, nil
}

// protectionMismatch describes where the read-back state differs from the requested patch.
func protectionMismatch(chip dap.TargetChipInfo, patch ProtectionPatch, st *ProtectionStatus) string {
	var out []string
	switch patch.RDP {
	case RDPModeLevel0:
		if st.RDPLevel != 0 {
			out = append(out, fmt.Sprintf("读保护仍为 Level %d", st.RDPLevel))
		}
	case RDPModeLevel1:
		if st.RDPLevel != 1 {
			out = append(out, fmt.Sprintf("读保护读回为 Level %d，未开启 Level 1", st.RDPLevel))
		}
	}
	switch patch.WRP {
	case WRPModeNone:
		if st.WRPActive {
			out = append(out, "写保护仍处于开启状态")
		}
	case WRPModeAll, WRPModeRange, WRPModeMask:
		if patch.WRP == WRPModeMask && patch.ProtectMask == 0 {
			if st.WRPActive {
				out = append(out, "写保护仍处于开启状态")
			}
		} else if !st.WRPActive {
			if chip.OBKind == dap.OBKindNRF52 {
				out = append(out, "nRF52 的 BPROT 写保护在复位后自动清除，需要由固件运行时设置")
			} else {
				out = append(out, "写保护未生效")
			}
		}
	}
	return strings.Join(out, "；")
}

func formatRDPLevel(level int) string {
	switch level {
	case 0:
		return "Level 0（未开启读保护 · 允许正常调试与读写）"
	case 1:
		return "Level 1（已开启读保护 · 禁止外部读取 Flash，降级回 Level 0 将自动全片擦除）"
	case 2:
		return "Level 2（永久锁定 · SWD 硬件熔断不可逆）"
	default:
		return fmt.Sprintf("Level %d", level)
	}
}

func formatMaskWRP(protectMask, validMask uint32) string {
	pm := protectMask & validMask
	if pm == 0 {
		return "未开启写保护 (0x00000000)"
	}
	if pm == validMask {
		return fmt.Sprintf("全片写保护已开启 (掩码 0x%08X)", pm)
	}
	var groups []string
	for b := uint32(0); b < 32; b++ {
		if (validMask&(1<<b)) != 0 && (pm&(1<<b)) != 0 {
			groups = append(groups, fmt.Sprintf("%d", b))
		}
	}
	return fmt.Sprintf("部分扇区写保护已开启 (掩码 0x%08X · 保护组: %s)", pm, strings.Join(groups, ","))
}

// ============================================================================
// 1. STM32F0 / F1 / F3 / GD32F10x / GD32F30x / APM32F1 / CH32F103 / AT32F403A
// ============================================================================

func readProtSTM32F1(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	obr, err := swd.ReadMem32(ctx, 0x4002201C) // FLASH_OBR
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_OBR (0x4002201C) 失败: %w", err)
	}
	nwrp, err := swd.ReadMem32(ctx, 0x40022020) // FLASH_WRPR (0 = protected, 1 = unprotected)
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_WRPR (0x40022020) 失败: %w", err)
	}

	rdpLevel := 0
	if chip.Family == "STM32F0" || chip.Family == "STM32F3" {
		switch (obr >> 1) & 0x03 {
		case 0:
			rdpLevel = 0
		case 3:
			rdpLevel = 2
		default:
			rdpLevel = 1
		}
	} else {
		if (obr & (1 << 1)) != 0 {
			rdpLevel = 1
		}
	}

	protectMask := ^nwrp
	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("%s Option Bytes (0x1FFFF800 / FLASH_OBR)", chip.Family),
		WRPStyle:       "mask",
		MaxSectorIndex: 31,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, 0xFFFFFFFF),
		Registers: map[string]string{
			"FLASH_OBR":  fmt.Sprintf("0x%08X", obr),
			"FLASH_WRPR": fmt.Sprintf("0x%08X", nwrp),
		},
	}, nil
}

func applyProtSTM32F1(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	const (
		fBase    = 0x40022000
		fKeyr    = fBase + 0x04
		fOptKeyr = fBase + 0x08
		fSr      = fBase + 0x0C
		fCr      = fBase + 0x10
		obAddr   = 0x1FFFF800

		crOPTPG     = 1 << 4
		crOPTER     = 1 << 5
		crSTRT      = 1 << 6
		crLOCK      = 1 << 7
		crOPTWRE    = 1 << 9
		crOBLLaunch = 1 << 13
		srBSY       = 1 << 0
		srErrs      = (1 << 2) | (1 << 4)
		srEOP       = 1 << 5
	)

	cur, err := readProtSTM32F1(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久硬件熔断状态，无法通过 SWD 解锁")
	}

	// Default Option Bytes: [0]=RDP, [1]=USER, [2]=Data0, [3]=Data1, [4..7]=WRP0..WRP3
	obBytes := [8]uint8{0xA5, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
	if chip.Family == "STM32F0" || chip.Family == "STM32F3" {
		obBytes[0] = 0xAA // STM32F0/F3 Level 0 magic is 0xAA (F1/GD32 is 0xA5!)
	}
	level0Byte := obBytes[0]

	// Preserve existing USER / Data0 / Data1 when currently readable (Level 0)
	if !cur.RDPActive {
		for i := 0; i < 8; i++ {
			if hw, rerr := swd.ReadMem16(ctx, obAddr+uint32(i*2)); rerr == nil {
				obBytes[i] = uint8(hw & 0xFF)
			} else {
				swd.ClearStickyErrors(ctx)
				break
			}
		}
	} else {
		// Reconstruct current WRP bytes from peripheral FLASH_WRPR
		nwrp := ^cur.ProtectMask
		obBytes[4] = uint8(nwrp & 0xFF)
		obBytes[5] = uint8((nwrp >> 8) & 0xFF)
		obBytes[6] = uint8((nwrp >> 16) & 0xFF)
		obBytes[7] = uint8((nwrp >> 24) & 0xFF)
	}

	// Apply RDP patch
	switch patch.RDP {
	case RDPModeLevel0:
		obBytes[0] = level0Byte
	case RDPModeLevel1:
		obBytes[0] = 0x00 // Safe Level 1 value (never 0xCC!)
	default:
		if cur.RDPActive {
			obBytes[0] = 0x00
		} else {
			obBytes[0] = level0Byte
		}
	}

	// Apply WRP patch (convert normalized protectMask -> active-low nWRP)
	protectMask := cur.ProtectMask
	switch patch.WRP {
	case WRPModeNone:
		protectMask = 0x00000000
	case WRPModeAll:
		protectMask = 0xFFFFFFFF
	case WRPModeMask:
		protectMask = patch.ProtectMask
	case WRPModeRange:
		var rerr error
		protectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, 31)
		if rerr != nil {
			return rerr
		}
	}
	nwrp := ^protectMask
	obBytes[4] = uint8(nwrp & 0xFF)
	obBytes[5] = uint8((nwrp >> 8) & 0xFF)
	obBytes[6] = uint8((nwrp >> 16) & 0xFF)
	obBytes[7] = uint8((nwrp >> 24) & 0xFF)

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "STM32F1 Option Bytes", fSr, srBSY, srErrs, srErrs|srEOP, srEOP, timeout)
	}

	// 1. Unlock FLASH_KEYR & FLASH_OPTKEYR
	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crLOCK) != 0 {
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return err
		}
	}
	if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x45670123); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0xCDEF89AB); err != nil {
		return err
	}
	cr, err = swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crOPTWRE) == 0 {
		return errors.New("解锁 FLASH_OPTKEYR (OPTWRE) 失败")
	}
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|srEOP); err != nil {
		return err
	}

	// 2. Erase Option Bytes (note: if cur.RDPActive && patch.RDP == Level0, hardware performs full Flash mass erase here!)
	if err := writeReg(ctx, swd, "FLASH_CR", fCr, crOPTWRE|crOPTER); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_CR", fCr, crOPTWRE|crOPTER|crSTRT); err != nil {
		return err
	}
	if err := waitBSY(20 * time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fCr, crLOCK)
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_CR", fCr, crOPTWRE); err != nil {
		return err
	}

	// 3. Program all 8 Option-Byte halfwords ([~byte : byte])
	for i := 0; i < 8; i++ {
		b := obBytes[i]
		if b == 0xFF {
			continue // Already 0xFFFF after OPTER!
		}
		hw := uint16(b) | (uint16(^b) << 8)
		if err := swd.WriteMem32(ctx, fCr, crOPTWRE|crOPTPG); err != nil {
			return err
		}
		if err := swd.WriteMem16(ctx, obAddr+uint32(i*2), hw); err != nil {
			swd.ClearStickyErrors(ctx)
			_ = swd.WriteMem32(ctx, fCr, crLOCK)
			return fmt.Errorf("写入选项字节 0x%08X 失败: %w", obAddr+uint32(i*2), err)
		}
		// Transitioning RDP 1 -> 0 triggers mass erase on writing RDP=0xA5/0xAA at index 0!
		if err := waitBSY(20 * time.Second); err != nil {
			_ = swd.WriteMem32(ctx, fCr, crLOCK)
			return err
		}
	}

	// 4. Re-lock and launch Option Byte reload / system reset
	if chip.Family == "STM32F0" || chip.Family == "STM32F3" {
		// OBL_LAUNCH immediately resets the chip, which may terminate the current SWD transaction; ignore fault.
		_ = swd.WriteMem32(ctx, fCr, crOPTWRE|crOBLLaunch)
		swd.ClearStickyErrors(ctx)
	} else {
		_ = swd.WriteMem32(ctx, fCr, crLOCK)
	}
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 2. STM32F2 / F4 / F7 / GD32F4xx / APM32F4xx (FLASH_OPTCR @ 0x40023C14)
// ============================================================================

func readProtSTM32F4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	optcr, err := swd.ReadMem32(ctx, 0x40023C14)
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_OPTCR (0x40023C14) 失败: %w", err)
	}
	rdpByte := uint8((optcr >> 8) & 0xFF)
	rdpLevel := 1
	switch rdpByte {
	case 0xAA:
		rdpLevel = 0
	case 0xCC:
		rdpLevel = 2
	}
	layout := stm32F4Layout(chip, optcr)
	bankMask := lowBits(layout.bits)
	protectMask := ^(optcr >> 16) & bankMask
	maxSector := layout.bits - 1
	validMask := bankMask
	regs := map[string]string{
		"FLASH_OPTCR": fmt.Sprintf("0x%08X (RDP=0x%02X)", optcr, rdpByte),
	}
	if layout.dualBank {
		optcr1, rerr := swd.ReadMem32(ctx, 0x40023C18)
		if rerr != nil {
			return nil, fmt.Errorf("读取 FLASH_OPTCR1 (0x40023C18) 失败: %w", rerr)
		}
		protectMask |= (^(optcr1 >> 16) & bankMask) << 12
		maxSector = 23
		validMask = 0x00FFFFFF
		regs["FLASH_OPTCR1"] = fmt.Sprintf("0x%08X", optcr1)
	}
	if !layout.isF7 && optcr&f4OptcrSPRMOD != 0 {
		layout.note = "SPRMOD=1：芯片使用 PCROP 保护模式，本工具不支持修改写保护位。"
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("%s FLASH_OPTCR (0x40023C14)", chip.Family),
		WRPStyle:       "mask",
		MaxSectorIndex: maxSector,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, validMask),
		Notice:         layout.note,
		Registers:      regs,
	}, nil
}

func applyProtSTM32F4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	const (
		fBase    = 0x40023C00
		fOptKeyr = fBase + 0x08
		fSr      = fBase + 0x0C
		fOptCr   = fBase + 0x14
		fOptCr1  = fBase + 0x18
		srBSY    = 1 << 16
		srErrs   = 0x000001F2 // OPERR | WRPERR | PGAERR | PGPERR | PGSERR | RDERR
		optLock  = 1 << 0
		optStrt  = 1 << 1
	)
	cur, err := readProtSTM32F4(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久锁定状态")
	}
	optcr, err := swd.ReadMem32(ctx, fOptCr)
	if err != nil {
		return err
	}
	layout := stm32F4Layout(chip, optcr)
	// With SPRMOD set, nWRP=1 enables PCROP, which only an RDP regression can undo.
	if !layout.isF7 && optcr&f4OptcrSPRMOD != 0 && patch.WRP != WRPModeKeep {
		return errors.New("芯片处于 PCROP 模式 (SPRMOD=1)，修改写保护位可能永久锁定扇区，已拒绝")
	}
	dualBank := layout.dualBank
	bankMask := lowBits(layout.bits)
	validMask := bankMask
	if dualBank {
		validMask = 0x00FFFFFF
	}
	var optcr1 uint32
	if dualBank {
		optcr1, err = swd.ReadMem32(ctx, fOptCr1)
		if err != nil {
			return err
		}
	}

	rdpByte := uint8((optcr >> 8) & 0xFF)
	switch patch.RDP {
	case RDPModeLevel0:
		rdpByte = 0xAA
	case RDPModeLevel1:
		rdpByte = 0x55
	}

	protectMask := cur.ProtectMask
	switch patch.WRP {
	case WRPModeNone:
		protectMask = 0
	case WRPModeAll:
		protectMask = validMask
	case WRPModeMask:
		if err := validateProtectMask(patch.ProtectMask, validMask, cur.MaxSectorIndex); err != nil {
			return err
		}
		protectMask = patch.ProtectMask & validMask
	case WRPModeRange:
		var rerr error
		protectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, cur.MaxSectorIndex)
		if rerr != nil {
			return rerr
		}
	}
	nwrp1 := ^protectMask & bankMask
	nwrp2 := ^(protectMask >> 12) & bankMask

	// Unlock OPTKEYR and verify unlock succeeded
	if (optcr & optLock) != 0 {
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x08192A3B); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x4C5D6E7F); err != nil {
			return err
		}
		optcr, err = swd.ReadMem32(ctx, fOptCr)
		if err != nil {
			return err
		}
		if (optcr & optLock) != 0 {
			return errors.New("解锁 STM32F4 FLASH_OPTCR 失败")
		}
	}

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "STM32F4 Option Bytes", fSr, srBSY, srErrs, srErrs|1, 1, timeout)
	}
	if err := waitBSY(3 * time.Second); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|1); err != nil {
		return err
	}

	if dualBank {
		newOpt1 := (optcr1 & ^uint32(0x0FFF0000)) | (nwrp2 << 16)
		if err := writeReg(ctx, swd, "FLASH_OPTCR1", fOptCr1, newOpt1); err != nil {
			return err
		}
	}
	// Only touch RDP, this part's nWRP field, OPTLOCK and OPTSTRT; other bits are BOR/USER/boot settings.
	newOpt := (optcr & ^(uint32(0x0000FF03) | bankMask<<16)) | (uint32(rdpByte) << 8) | (nwrp1 << 16)
	if err := writeReg(ctx, swd, "FLASH_OPTCR", fOptCr, newOpt); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_OPTCR(OPTSTRT)", fOptCr, newOpt|optStrt); err != nil {
		return err
	}
	// F4 1MB/2MB mass erase during RDP Level 1 -> Level 0 can take up to 25 seconds!
	if err := waitBSY(35 * time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fOptCr, newOpt|optLock)
		return err
	}
	_ = swd.WriteMem32(ctx, fOptCr, newOpt|optLock)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 3. STM32C0 / G0 / G4 / L4 (0x40022000) & STM32WL / WB (0x58004000)
// ============================================================================

func readProtSTM32G0G4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	return readProtSTM32G0G4At(ctx, swd, chip, 0x40022000)
}

func readProtSTM32WL(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	return readProtSTM32G0G4At(ctx, swd, chip, 0x58004000)
}

func readProtSTM32G0G4At(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, fBase uint32) (*ProtectionStatus, error) {
	optrAddr := fBase + 0x20
	wrp1aAddr := fBase + 0x2C
	wrp1bAddr := fBase + 0x30
	optr, err := swd.ReadMem32(ctx, optrAddr)
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_OPTR (0x%08X) 失败: %w", optrAddr, err)
	}
	wrp1a, err := swd.ReadMem32(ctx, wrp1aAddr)
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_WRP1AR (0x%08X) 失败: %w", wrp1aAddr, err)
	}
	wrp1b, err := swd.ReadMem32(ctx, wrp1bAddr)
	if err != nil {
		return nil, fmt.Errorf("读取 FLASH_WRP1BR (0x%08X) 失败: %w", wrp1bAddr, err)
	}

	geo := g0g4BankGeometry(chip, optr)
	dualBank, pagesPerBank := geo.dualBank, geo.pagesPerBank

	rdpByte := uint8(optr & 0xFF)
	rdpLevel := 1
	switch rdpByte {
	case 0xAA:
		rdpLevel = 0
	case 0xCC:
		rdpLevel = 2
	}

	decodeRegion := func(v uint32) (int, int, bool) {
		s := int(v & geo.fieldMask)
		e := int((v >> 16) & geo.fieldMask)
		return s, e, s <= e
	}

	strt1A, end1A, act1A := decodeRegion(wrp1a)
	strt1B, end1B, act1B := decodeRegion(wrp1b)

	regs := map[string]string{
		"FLASH_OPTR":   fmt.Sprintf("0x%08X (RDP=0x%02X)", optr, rdpByte),
		"FLASH_WRP1AR": fmt.Sprintf("0x%08X (STRT=%d, END=%d)", wrp1a, strt1A, end1A),
		"FLASH_WRP1BR": fmt.Sprintf("0x%08X (STRT=%d, END=%d)", wrp1b, strt1B, end1B),
	}

	var parts []string
	sIdx, eIdx := -1, -1
	wrpActive := false
	addRange := func(label string, s, e, globalOff int) {
		wrpActive = true
		if sIdx < 0 {
			sIdx, eIdx = s+globalOff, e+globalOff
		}
		parts = append(parts, fmt.Sprintf("%s (页 %d–%d)", label, s+globalOff, e+globalOff))
	}
	if act1A {
		addRange("Bank1 区域A", strt1A, end1A, 0)
	}
	if act1B {
		addRange("Bank1 区域B", strt1B, end1B, 0)
	}

	maxPages := pagesPerBank - 1
	if dualBank {
		maxPages = 2*pagesPerBank - 1
	}
	if dualBank || geo.allWRP {
		label, off := "Bank2 区域", int(pagesPerBank)
		if !dualBank {
			label, off = "区域", 0
		}
		for _, reg := range []struct {
			name, region string
			addr         uint32
		}{{"FLASH_WRP2AR", "C", fBase + 0x4C}, {"FLASH_WRP2BR", "D", fBase + 0x50}} {
			v, rerr := swd.ReadMem32(ctx, reg.addr)
			if rerr != nil {
				return nil, fmt.Errorf("读取 %s (0x%08X) 失败: %w", reg.name, reg.addr, rerr)
			}
			s, e, act := decodeRegion(v)
			regs[reg.name] = fmt.Sprintf("0x%08X (STRT=%d, END=%d)", v, s, e)
			if act {
				suffix := reg.region
				if dualBank {
					suffix = map[string]string{"C": "A", "D": "B"}[reg.region]
				}
				addRange(label+suffix, s, e, off)
			}
		}
	}

	wrpText := "未开启写保护"
	if len(parts) > 0 {
		wrpText = "页写保护已开启：" + strings.Join(parts, " + ")
	}

	ctrlName := fmt.Sprintf("%s FLASH_OPTR / WRP1AR (0x%08X)", chip.Family, optrAddr)
	if dualBank {
		ctrlName = fmt.Sprintf("%s 双 Bank FLASH_OPTR / WRP1-2 (0x%08X)", chip.Family, optrAddr)
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     ctrlName,
		WRPStyle:       "range",
		MaxSectorIndex: maxPages,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      wrpActive,
		StartSector:    sIdx,
		EndSector:      eIdx,
		WRPText:        wrpText,
		Registers:      regs,
	}, nil
}

func applyProtSTM32G0G4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	return applyProtSTM32G0G4At(ctx, swd, chip, patch, 0x40022000, false)
}

func applyProtSTM32WL(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	return applyProtSTM32G0G4At(ctx, swd, chip, patch, 0x58004000, true)
}

func applyProtSTM32G0G4At(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch, fBase uint32, checkWLFlags bool) error {
	var (
		fKeyr    = fBase + 0x08
		fOptKeyr = fBase + 0x0C
		fSr      = fBase + 0x10
		fCr      = fBase + 0x14
		fOptr    = fBase + 0x20
		fWrp1ar  = fBase + 0x2C
		fWrp1br  = fBase + 0x30
		fWrp2ar  = fBase + 0x4C
		fWrp2br  = fBase + 0x50
	)
	const (
		srBSY1    = 1 << 16
		srBSY2    = 1 << 17
		srCFGBSY  = 1 << 18
		srPESD    = 1 << 19
		srErrs    = 0x0000C3FA
		crOptStrt = 1 << 17
		crOBL     = 1 << 27
		crOptLock = 1 << 30
		crLock    = 1 << 31
	)
	cur, err := readProtSTM32G0G4At(ctx, swd, chip, fBase)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久锁定状态")
	}
	if checkWLFlags {
		sr, serr := swd.ReadMem32(ctx, fSr)
		if serr != nil {
			return fmt.Errorf("读取 FLASH_SR (0x%08X) 失败: %w", fSr, serr)
		}
		if sr&srPESD != 0 {
			return errors.New("STM32WL/WB Flash 操作正被 CPU2 无线协议栈挂起 (PESD=1)，请先复位或停止射频栈后重试")
		}
	}

	optr, err := swd.ReadMem32(ctx, fOptr)
	if err != nil {
		return err
	}
	wrp1a, err := swd.ReadMem32(ctx, fWrp1ar)
	if err != nil {
		return err
	}
	wrp1b, err := swd.ReadMem32(ctx, fWrp1br)
	if err != nil {
		return err
	}
	geo := g0g4BankGeometry(chip, optr)
	dualBank := geo.dualBank
	useWrp2 := dualBank || geo.allWRP
	var wrp2a, wrp2b uint32
	if useWrp2 {
		wrp2a, err = swd.ReadMem32(ctx, fWrp2ar)
		if err != nil {
			return err
		}
		wrp2b, err = swd.ReadMem32(ctx, fWrp2br)
		if err != nil {
			return err
		}
	}

	switch patch.RDP {
	case RDPModeLevel0:
		optr = (optr & ^uint32(0xFF)) | 0xAA
	case RDPModeLevel1:
		optr = (optr & ^uint32(0xFF)) | 0xBB
	}

	writeWRP := patch.WRP != WRPModeKeep
	if writeWRP {
		var werr error
		wrp1a, wrp1b, wrp2a, wrp2b, werr = computeRangeWRPRegs(chip.Family, geo, cur.MaxSectorIndex, patch)
		if werr != nil {
			return werr
		}
	}

	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crLock) != 0 {
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return err
		}
		if (cr & crLock) != 0 {
			return errors.New("解锁 FLASH_CR (LOCK) 失败")
		}
	}
	if (cr & crOptLock) != 0 {
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x08192A3B); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x4C5D6E7F); err != nil {
			return err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return err
		}
		if (cr & crOptLock) != 0 {
			return errors.New("解锁 FLASH_CR (OPTLOCK) 失败")
		}
	}

	bsyMask := uint32(srBSY1)
	if dualBank {
		bsyMask |= srBSY2
	}
	if checkWLFlags {
		bsyMask |= srCFGBSY
	}
	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, chip.Family+" Option Bytes", fSr, bsyMask, srErrs, srErrs|1, 1, timeout)
	}
	if err := waitBSY(3 * time.Second); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|1); err != nil {
		return err
	}

	if err := writeReg(ctx, swd, "FLASH_OPTR", fOptr, optr); err != nil {
		return err
	}
	if writeWRP {
		if err := writeReg(ctx, swd, "FLASH_WRP1AR", fWrp1ar, wrp1a); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_WRP1BR", fWrp1br, wrp1b); err != nil {
			return err
		}
		if useWrp2 {
			if err := writeReg(ctx, swd, "FLASH_WRP2AR", fWrp2ar, wrp2a); err != nil {
				return err
			}
			if err := writeReg(ctx, swd, "FLASH_WRP2BR", fWrp2br, wrp2b); err != nil {
				return err
			}
		}
	}

	if err := writeReg(ctx, swd, "FLASH_CR(OPTSTRT)", fCr, crOptStrt); err != nil {
		return err
	}
	if err := waitBSY(25 * time.Second); err != nil {
		return err
	}

	// Trigger OBL_LAUNCH (resets target immediately; SWD transaction may fault as target resets)
	_ = swd.WriteMem32(ctx, fCr, crOBL)
	swd.ClearStickyErrors(ctx)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 4. STM32H7 (FLASH_OPTSR_CUR/PRG @ 0x5200201C/20, WPSN Bank1 & Bank2)
// ============================================================================

func readProtSTM32H7(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	optsr, err := swd.ReadMem32(ctx, 0x5200201C)
	if err != nil {
		return nil, fmt.Errorf("读取 STM32H7 FLASH_OPTSR_CUR 失败: %w", err)
	}
	wpsn1, err := swd.ReadMem32(ctx, 0x52002038)
	if err != nil {
		return nil, fmt.Errorf("读取 STM32H7 FLASH_WPSN_CUR1R 失败: %w", err)
	}
	rdpByte := uint8((optsr >> 8) & 0xFF)
	rdpLevel := 1
	switch rdpByte {
	case 0xAA:
		rdpLevel = 0
	case 0xCC:
		rdpLevel = 2
	}

	layout := stm32H7Layout(chip)
	protectMask := layout.protectedBits(wpsn1)
	maxSector := layout.bitsPerBank - 1
	validMask := lowBits(layout.bitsPerBank)
	regs := map[string]string{
		"FLASH_OPTSR_CUR":  fmt.Sprintf("0x%08X", optsr),
		"FLASH_WPSN_CUR1R": fmt.Sprintf("0x%08X", wpsn1),
	}
	if layout.dualBank {
		wpsn2, rerr := swd.ReadMem32(ctx, 0x52002138)
		if rerr != nil {
			return nil, fmt.Errorf("读取 STM32H7 FLASH_WPSN_CUR2R 失败: %w", rerr)
		}
		protectMask |= layout.protectedBits(wpsn2) << layout.bitsPerBank
		maxSector = 2*layout.bitsPerBank - 1
		validMask |= lowBits(layout.bitsPerBank) << layout.bitsPerBank
		regs["FLASH_WPSN_CUR2R"] = fmt.Sprintf("0x%08X", wpsn2)
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     "STM32H7 FLASH_OPTSR / WPSN (0x5200201C)",
		WRPStyle:       "mask",
		MaxSectorIndex: maxSector,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, validMask),
		Notice:         layout.note,
		Registers:      regs,
	}, nil
}

func applyProtSTM32H7(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	const (
		fBase        = 0x52002000
		fOptKeyr     = fBase + 0x08
		fOptCr       = fBase + 0x18
		fOptSrCur    = fBase + 0x1C
		fOptSrPrg    = fBase + 0x20
		fOptCcr      = fBase + 0x24
		fWpsnPrg1r   = fBase + 0x3C
		fWpsnPrg2r   = fBase + 0x13C
		optBusy      = 1 << 0
		optChangeErr = 1 << 30
	)
	cur, err := readProtSTM32H7(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久锁定状态")
	}
	layout := stm32H7Layout(chip)
	dualBank := layout.dualBank
	validMask := lowBits(layout.bitsPerBank)
	if dualBank {
		validMask |= validMask << layout.bitsPerBank
	}

	// Read OPTSR_PRG (NOT OPTSR_CUR, which contains volatile status/busy/error flags!)
	// and modify ONLY the RDP [15:8] field when requested.
	optsrPrg, err := swd.ReadMem32(ctx, fOptSrPrg)
	if err != nil {
		return fmt.Errorf("读取 STM32H7 FLASH_OPTSR_PRG 失败: %w", err)
	}
	switch patch.RDP {
	case RDPModeLevel0:
		optsrPrg = (optsrPrg & ^uint32(0xFF00)) | (0xAA << 8)
	case RDPModeLevel1:
		optsrPrg = (optsrPrg & ^uint32(0xFF00)) | (0x55 << 8)
	}

	protectMask := cur.ProtectMask
	switch patch.WRP {
	case WRPModeNone:
		protectMask = 0
	case WRPModeAll:
		protectMask = validMask
	case WRPModeMask:
		if err := validateProtectMask(patch.ProtectMask, validMask, cur.MaxSectorIndex); err != nil {
			return err
		}
		protectMask = patch.ProtectMask & validMask
	case WRPModeRange:
		var rerr error
		protectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, cur.MaxSectorIndex)
		if rerr != nil {
			return rerr
		}
	}

	wpsnPrg1, err := swd.ReadMem32(ctx, fWpsnPrg1r)
	if err != nil {
		return fmt.Errorf("读取 STM32H7 FLASH_WPSN_PRG1R 失败: %w", err)
	}
	wpsnPrg1 = layout.wpsnValue(wpsnPrg1, protectMask)

	var wpsnPrg2 uint32
	if dualBank {
		wpsnPrg2, err = swd.ReadMem32(ctx, fWpsnPrg2r)
		if err != nil {
			return fmt.Errorf("读取 STM32H7 FLASH_WPSN_PRG2R 失败: %w", err)
		}
		wpsnPrg2 = layout.wpsnValue(wpsnPrg2, protectMask>>layout.bitsPerBank)
	}

	optcr, err := swd.ReadMem32(ctx, fOptCr)
	if err != nil {
		return err
	}
	if (optcr & 1) != 0 {
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x08192A3B); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x4C5D6E7F); err != nil {
			return err
		}
		optcr, err = swd.ReadMem32(ctx, fOptCr)
		if err != nil {
			return err
		}
		if (optcr & 1) != 0 {
			return errors.New("解锁 STM32H7 FLASH_OPTCR (OPTLOCK) 失败")
		}
	}

	// Clear any previous OPTCHANGEERR flag before starting programming
	if err := writeReg(ctx, swd, "FLASH_OPTCCR", fOptCcr, optChangeErr); err != nil {
		return err
	}
	if patch.RDP != RDPModeKeep {
		if err := writeReg(ctx, swd, "FLASH_OPTSR_PRG", fOptSrPrg, optsrPrg); err != nil {
			return err
		}
	}
	if patch.WRP != WRPModeKeep {
		if err := writeReg(ctx, swd, "FLASH_WPSN_PRG1R", fWpsnPrg1r, wpsnPrg1); err != nil {
			return err
		}
		if dualBank {
			if err := writeReg(ctx, swd, "FLASH_WPSN_PRG2R", fWpsnPrg2r, wpsnPrg2); err != nil {
				return err
			}
		}
	}
	if err := writeReg(ctx, swd, "FLASH_OPTCR(OPTSTART)", fOptCr, 1<<1); err != nil {
		return err
	}

	if err := waitFlashStatus(ctx, swd, "STM32H7 Option Bytes", fOptSrCur, optBusy, optChangeErr, 0, 0, 30*time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fOptCcr, optChangeErr)
		_ = swd.WriteMem32(context.Background(), fOptCr, 1)
		return err
	}
	_ = swd.WriteMem32(ctx, fOptCr, 1) // OPTLOCK
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 5. Puya PY32F0xx (FLASH_OPTR @ 0x40022020, FLASH_WRPR @ 0x4002202C)
// ============================================================================

func readProtPY32F0(ctx context.Context, swd *dap.Client) (*ProtectionStatus, error) {
	optr, err := swd.ReadMem32(ctx, 0x40022020)
	if err != nil {
		return nil, err
	}
	wrpr, err := swd.ReadMem32(ctx, 0x4002202C)
	if err != nil {
		return nil, err
	}
	rdpByte := uint8(optr & 0xFF)
	rdpLevel := 1
	if rdpByte == 0xAA {
		rdpLevel = 0
	}
	protectMask := (^wrpr) & 0xFFFF
	return &ProtectionStatus{
		Supported:      true,
		Controller:     "PY32F0 FLASH_OPTR / WRPR (0x40022020)",
		WRPStyle:       "mask",
		MaxSectorIndex: 15,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, 0xFFFF),
		Registers: map[string]string{
			"FLASH_OPTR": fmt.Sprintf("0x%08X", optr),
			"FLASH_WRPR": fmt.Sprintf("0x%08X", wrpr),
		},
	}, nil
}

func applyProtPY32F0(ctx context.Context, swd *dap.Client, patch ProtectionPatch) error {
	const (
		fBase     = 0x40022000
		fKeyr     = fBase + 0x08
		fOptKeyr  = fBase + 0x0C
		fSr       = fBase + 0x10
		fCr       = fBase + 0x14
		fOptr     = fBase + 0x20
		fWrpr     = fBase + 0x2C
		srBSY     = 1 << 16
		srErrs    = (1 << 4) | (1 << 15) // WRPERR | OPTVERR
		crOptStrt = 1 << 17
		crOBL     = 1 << 27
		crOptLock = 1 << 30
		crLock    = 1 << 31
	)
	cur, err := readProtPY32F0(ctx, swd)
	if err != nil {
		return err
	}
	optr, err := swd.ReadMem32(ctx, fOptr)
	if err != nil {
		return err
	}
	switch patch.RDP {
	case RDPModeLevel0:
		optr = (optr & ^uint32(0xFF)) | 0xAA
	case RDPModeLevel1:
		optr = (optr & ^uint32(0xFF)) | 0x55
	}
	protectMask := cur.ProtectMask
	switch patch.WRP {
	case WRPModeNone:
		protectMask = 0
	case WRPModeAll:
		protectMask = 0xFFFF
	case WRPModeMask:
		if err := validateProtectMask(patch.ProtectMask, 0xFFFF, 15); err != nil {
			return err
		}
		protectMask = patch.ProtectMask & 0xFFFF
	case WRPModeRange:
		var rerr error
		protectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, 15)
		if rerr != nil {
			return rerr
		}
	}

	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crLock) != 0 {
		if err := writeReg(ctx, swd, "PY32 FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "PY32 FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return err
		}
	}
	cr, err = swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crOptLock) != 0 {
		if err := writeReg(ctx, swd, "PY32 FLASH_OPTKEYR", fOptKeyr, 0x08192A3B); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "PY32 FLASH_OPTKEYR", fOptKeyr, 0x4C5D6E7F); err != nil {
			return err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return err
		}
		if (cr & crOptLock) != 0 {
			return errors.New("解锁 PY32F0 FLASH_OPTKEYR 失败")
		}
	}
	if err := writeReg(ctx, swd, "PY32 FLASH_SR", fSr, srErrs|1); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "PY32 FLASH_OPTR", fOptr, optr); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "PY32 FLASH_WRPR", fWrpr, (^protectMask)&0xFFFF); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "PY32 FLASH_CR(OPTSTRT)", fCr, crOptStrt); err != nil {
		return err
	}
	// Vendor HAL: option programming only starts after this write to the option area.
	if err := writeReg(ctx, swd, "PY32 选项字节触发", 0x40022080, 0xFF); err != nil {
		return err
	}
	if err := waitFlashStatus(ctx, swd, "PY32F0 Option Bytes", fSr, srBSY, srErrs, srErrs|1, 1, 10*time.Second); err != nil {
		return err
	}
	_ = swd.WriteMem32(ctx, fCr, crOBL) // OBL_LAUNCH triggers reset immediately
	swd.ClearStickyErrors(ctx)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 6. Nordic nRF52 (UICR.APPROTECT @ 0x10001208, BPROT.CONFIG0 @ 0x40000600)
// ============================================================================

func readProtNRF52(ctx context.Context, swd *dap.Client) (*ProtectionStatus, error) {
	approt, err := swd.ReadMem32(ctx, dap.NRF52UICRAPProtect)
	if err != nil {
		present, locked, cerr := swd.NRF52CtrlAPStatus(ctx)
		if cerr != nil || !present || !locked {
			return nil, fmt.Errorf("读取 nRF52 UICR.APPROTECT 失败: %w", err)
		}
		return &ProtectionStatus{
			Supported:      true,
			Controller:     "Nordic nRF52 APPROTECT / BPROT",
			WRPStyle:       "mask",
			MaxSectorIndex: 31,
			StartSector:    -1,
			EndSector:      -1,
			RDPLevel:       1,
			RDPActive:      true,
			RDPText:        formatRDPLevel(1),
			WRPText:        "芯片已开启 APPROTECT 锁定",
			Notice:         "解除读保护会通过 CTRL-AP 擦除整片 Flash、UICR 与 RAM。",
		}, nil
	}
	bprot0, _ := swd.ReadMem32(ctx, 0x40000600)
	low := approt & 0xFF
	rdpActive := low != 0xFF && low != dap.NRF52APProtHwDisabled
	lvl := 0
	notice := ""
	if rdpActive {
		lvl = 1
	} else if nrf52Hardened(ctx, swd) {
		if low == 0xFF {
			notice = "该版本带增强 APPROTECT：UICR.APPROTECT 为 0xFF，断电或复位引脚复位后会重新锁定，应用 Level 0 可写入 0x5A。"
		} else {
			notice = "该版本带增强 APPROTECT：固件启动时还需关闭 APPROTECT（MDK 8.45.0+ 默认如此），否则复位后仍会锁定。"
		}
	}
	return &ProtectionStatus{
		Supported:      true,
		Controller:     "Nordic nRF52 UICR.APPROTECT / BPROT",
		WRPStyle:       "mask",
		MaxSectorIndex: 31,
		RDPLevel:       lvl,
		RDPActive:      rdpActive,
		RDPText:        formatRDPLevel(lvl),
		WRPActive:      bprot0 != 0,
		ProtectMask:    bprot0,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(bprot0, 0xFFFFFFFF),
		Notice:         notice,
		Registers: map[string]string{
			"UICR_APPROTECT": fmt.Sprintf("0x%08X", approt),
			"BPROT_CONFIG0":  fmt.Sprintf("0x%08X", bprot0),
		},
	}, nil
}

func nrf52Hardened(ctx context.Context, swd *dap.Client) bool {
	part, err := swd.ReadMem32(ctx, dap.NRF52FICRPartAddr)
	if err != nil {
		swd.ClearStickyErrors(ctx)
		return false
	}
	variant, err := swd.ReadMem32(ctx, dap.NRF52FICRVariantAddr)
	if err != nil {
		swd.ClearStickyErrors(ctx)
		return false
	}
	return dap.NRF52NeedsHwDisable(part, variant)
}

// recoverNRF52 lifts APPROTECT the way OpenOCD's nrf52_recover does: CTRL-AP ERASEALL
// wipes flash, UICR and RAM even while the AHB-AP is blocked.
func recoverNRF52(ctx context.Context, swd *dap.Client) error {
	for _, v := range []uint32{0, 1} {
		if err := swd.WriteAP(ctx, dap.NRFCtrlAP, dap.NRFCtrlAPEraseAll, v); err != nil {
			return fmt.Errorf("触发 nRF52 CTRL-AP ERASEALL 失败: %w", err)
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		time.Sleep(50 * time.Millisecond)
		st, err := swd.ReadAP(ctx, dap.NRFCtrlAP, dap.NRFCtrlAPEraseStatus)
		if err != nil {
			return fmt.Errorf("读取 nRF52 ERASEALLSTATUS 失败: %w", err)
		}
		if st == 0 {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("等待 nRF52 CTRL-AP ERASEALL 超时")
		}
	}
	for _, w := range []struct {
		reg uint8
		val uint32
	}{{dap.NRFCtrlAPReset, 1}, {dap.NRFCtrlAPReset, 0}, {dap.NRFCtrlAPEraseAll, 0}} {
		if err := swd.WriteAP(ctx, dap.NRFCtrlAP, w.reg, w.val); err != nil {
			return fmt.Errorf("nRF52 CTRL-AP 复位失败: %w", err)
		}
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := swd.ConnectSWD(ctx, 1_000_000); err != nil {
		return err
	}
	_, locked, err := swd.NRF52CtrlAPStatus(ctx)
	if err != nil {
		return fmt.Errorf("读取 nRF52 APPROTECTSTATUS 失败: %w", err)
	}
	if locked {
		return errors.New("nRF52 CTRL-AP 擦除后仍处于锁定状态（请检查 UICR.ERASEPROTECT 与供电）")
	}
	return nil
}

func applyProtNRF52(ctx context.Context, swd *dap.Client, patch ProtectionPatch) error {
	const (
		nvmcReady    = 0x4001E400
		nvmcConfig   = 0x4001E504
		nvmcEraseAll = 0x4001E50C
		bprotConfig0 = 0x40000600
	)
	if present, locked, err := swd.NRF52CtrlAPStatus(ctx); err == nil && present && locked {
		if patch.RDP != RDPModeLevel0 {
			return errors.New("nRF52 已开启 APPROTECT 锁定，需先解除读保护（会擦除整片 Flash 与 UICR）")
		}
		if err := recoverNRF52(ctx, swd); err != nil {
			return err
		}
		_ = swd.ResetHalt(ctx)
		swd.ClearStickyErrors(ctx)
	}
	cur, err := readProtNRF52(ctx, swd)
	if err != nil {
		return err
	}

	waitReady := func() error {
		dl := time.Now().Add(10 * time.Second)
		for time.Now().Before(dl) {
			if err := ctx.Err(); err != nil {
				return err
			}
			r, rerr := swd.ReadMem32(ctx, nvmcReady)
			if rerr != nil {
				return fmt.Errorf("读取 nRF52 NVMC.READY 失败: %w", rerr)
			}
			if (r & 1) != 0 {
				return nil
			}
			time.Sleep(2 * time.Millisecond)
		}
		return errors.New("等待 nRF52 NVMC Ready 超时")
	}
	writeUICRAPProtect := func(val uint32) error {
		if err := writeReg(ctx, swd, "NVMC.CONFIG(WEN)", nvmcConfig, 1); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "UICR.APPROTECT", dap.NRF52UICRAPProtect, val); err != nil {
			_ = swd.WriteMem32(context.Background(), nvmcConfig, 0)
			return err
		}
		if err := waitReady(); err != nil {
			_ = swd.WriteMem32(context.Background(), nvmcConfig, 0)
			return err
		}
		return writeReg(ctx, swd, "NVMC.CONFIG(REN)", nvmcConfig, 0)
	}

	// Only trigger NVMC.ERASEALL when APPROTECT is ACTUALLY active — never mass-erase
	// an already-unlocked nRF52 (e.g. after flashing firmware or when only clearing BPROT)!
	if patch.RDP == RDPModeLevel0 && cur.RDPActive {
		if err := writeReg(ctx, swd, "NVMC.CONFIG(EEN)", nvmcConfig, 2); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "NVMC.ERASEALL", nvmcEraseAll, 1); err != nil {
			_ = swd.WriteMem32(context.Background(), nvmcConfig, 0)
			return err
		}
		if err := waitReady(); err != nil {
			_ = swd.WriteMem32(context.Background(), nvmcConfig, 0)
			return err
		}
		if err := writeReg(ctx, swd, "NVMC.CONFIG(REN)", nvmcConfig, 0); err != nil {
			return err
		}
	} else if patch.RDP == RDPModeLevel1 && !cur.RDPActive {
		if err := writeUICRAPProtect(0xFFFFFF00); err != nil {
			return err
		}
	}
	// Hardened revisions re-lock on the next pin/power reset unless UICR says HwDisabled.
	// Writing 0x5A over an erased 0xFF only clears bits, so nothing else is touched.
	if patch.RDP == RDPModeLevel0 && nrf52Hardened(ctx, swd) {
		v, err := swd.ReadMem32(ctx, dap.NRF52UICRAPProtect)
		if err != nil {
			return fmt.Errorf("读取 nRF52 UICR.APPROTECT 失败: %w", err)
		}
		if v&0xFF != dap.NRF52APProtHwDisabled {
			if err := writeUICRAPProtect(0xFFFFFF00 | dap.NRF52APProtHwDisabled); err != nil {
				return err
			}
		}
	}

	switch patch.WRP {
	case WRPModeNone:
		// Note: nRF52 BPROT bits are sticky until hardware reset; writing 0 + Reset clears them cleanly.
		if err := writeReg(ctx, swd, "BPROT.CONFIG0", bprotConfig0, 0); err != nil {
			return err
		}
	case WRPModeAll:
		if err := writeReg(ctx, swd, "BPROT.CONFIG0", bprotConfig0, 0xFFFFFFFF); err != nil {
			return err
		}
	case WRPModeMask:
		if err := writeReg(ctx, swd, "BPROT.CONFIG0", bprotConfig0, patch.ProtectMask); err != nil {
			return err
		}
	case WRPModeRange:
		mask, rerr := rangeToBitMask(patch.StartSector, patch.EndSector, 31)
		if rerr != nil {
			return rerr
		}
		if err := writeReg(ctx, swd, "BPROT.CONFIG0", bprotConfig0, mask); err != nil {
			return err
		}
	}
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 7. Generic Option-Byte FLM Execution (*_OPT.FLM / *_OB.FLM)
// ============================================================================

func applyProtViaOptionFLM(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	optFLM *flashalgo.ParsedFLM,
	patch ProtectionPatch,
) (*ProtectionStatus, error) {
	if err := CheckRawOptionBytesSafe(patch.OptionBytes, optFLM.Device.Name); err != nil {
		return nil, err
	}
	img := &flashalgo.FirmwareImage{
		Format: "bin",
		Segments: []flashalgo.Segment{{
			Address: optFLM.Device.DevAddr,
			Data:    patch.OptionBytes,
			Size:    len(patch.OptionBytes),
		}},
		TotalBytes:     len(patch.OptionBytes),
		LowestAddress:  optFLM.Device.DevAddr,
		HighestAddress: optFLM.Device.DevAddr + uint32(len(patch.OptionBytes)),
	}
	ramBase := patch.RAMBase
	if ramBase == 0 {
		ramBase = chip.RAMBase
	}
	ramSize := patch.RAMSize
	if ramSize == 0 {
		ramSize = chip.RAMSize
	}
	_, err := programViaFLM(ctx, swd, chip, FlashOptions{
		Image:     img,
		FLM:       optFLM,
		AlgoName:  optFLM.Device.Name,
		EraseMode: EraseSector,
		Verify:    false,
	}, ramBase, ramSize)
	if err != nil {
		return nil, err
	}
	_ = swd.ResetAndRun(ctx)
	return &ProtectionStatus{
		Supported:  true,
		Controller: optFLM.Device.Name,
		WRPStyle:   "flm",
		RDPText:    fmt.Sprintf("已通过 %s 写入选项字节 (0x%08X: %s)", optFLM.Device.Name, optFLM.Device.DevAddr, strings.ToUpper(hex.EncodeToString(patch.OptionBytes))),
		WRPText:    "已通过选项字节算法更新",
	}, nil
}

func validateProtectMask(mask, validMask, maxBit uint32) error {
	if (mask & ^validMask) != 0 {
		return fmt.Errorf("写保护掩码 0x%08X 包含超出该芯片支持范围的扇区位（有效范围 0..%d，掩码上限 0x%08X）", mask, maxBit, validMask)
	}
	return nil
}

func rangeToBitMask(start, end, maxBit uint32) (uint32, error) {
	if start > end {
		return 0, fmt.Errorf("写保护起始扇区 (%d) 不能大于结束扇区 (%d)", start, end)
	}
	if end > maxBit {
		return 0, fmt.Errorf("写保护扇区范围 %d–%d 超出该芯片最大扇区号 %d", start, end, maxBit)
	}
	var m uint32
	for i := start; i <= end; i++ {
		m |= 1 << i
	}
	return m, nil
}

func bitMaskToDisjointSpans(mask uint32) [][2]uint32 {
	var spans [][2]uint32
	inRun := false
	var start uint32
	for i := uint32(0); i < 32; i++ {
		set := (mask & (1 << i)) != 0
		if set && !inRun {
			start = i
			inRun = true
		} else if !set && inRun {
			spans = append(spans, [2]uint32{start, i - 1})
			inRun = false
		}
	}
	if inRun {
		spans = append(spans, [2]uint32{start, 31})
	}
	return spans
}
