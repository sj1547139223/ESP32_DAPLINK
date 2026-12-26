package flasher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
)

// ============================================================================
// 11. Artery AT32 (AT32F403A / F407 / F413 / F415 / F421 / F423 / F425 / F402 /
//     F405 / F435 / F437 / WB415) — verified against OpenOCD artery.c & Artery SDK
// ============================================================================

type at32Layout struct {
	seriesLabel string
	flashBase   uint32
	crmBase     uint32
	usdBase     uint32
	hasFapHL    bool // FLASH_USD bit 26 (0xCC permanent high-level FAP lock — strictly blocked!)
	hasEppExt   bool // AT32F435/F437: EPPS1 @ +0x2C, USD EPP_EXT @ +0x14
	hasEopb0    bool // AT32F435/F437: USD EOPB0 @ +0x10 (ZW/SRAM split; default 0x05FA)
}

func at32OptionLayout(chip dap.TargetChipInfo) at32Layout {
	id := strings.ToUpper(chip.Family + " " + chip.Name)
	dbg := chip.DbgIDCode
	top12 := dbg >> 20
	nib16 := (dbg >> 16) & 0xF
	seriesPfx := dbg & 0xFFFFF000

	switch {
	case (top12 == 0x700 && nib16 == 0x8) || strings.Contains(id, "F435") || strings.Contains(id, "F437") || strings.Contains(id, "F43X"):
		return at32Layout{
			seriesLabel: "AT32F435/F437",
			flashBase:   0x40023C00,
			crmBase:     0x40023800,
			usdBase:     0x1FFFC000,
			hasFapHL:    false,
			hasEppExt:   true,
			hasEopb0:    true,
		}
	case (top12 == 0x700 && nib16 == 0xA) || seriesPfx == 0x70032000 || strings.Contains(id, "F423"):
		return at32Layout{
			seriesLabel: "AT32F423",
			flashBase:   0x40023C00,
			crmBase:     0x40023800,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	case seriesPfx == 0x70053000 || seriesPfx == 0x70042000 || strings.Contains(id, "F405") || strings.Contains(id, "F402"):
		return at32Layout{
			seriesLabel: "AT32F402/F405",
			flashBase:   0x40023C00,
			crmBase:     0x40023800,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	case (top12 == 0x500 && (nib16 == 0x1 || nib16 == 0x2)) || strings.Contains(id, "F421"):
		return at32Layout{
			seriesLabel: "AT32F421",
			flashBase:   0x40022000,
			crmBase:     0x40021000,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	case (top12 == 0x500 && nib16 == 0x9) || strings.Contains(id, "F425"):
		return at32Layout{
			seriesLabel: "AT32F425",
			flashBase:   0x40022000,
			crmBase:     0x40021000,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	case dbg == 0x70030250 || strings.Contains(id, "WB415") || strings.Contains(id, "F415"):
		return at32Layout{
			seriesLabel: "AT32F415/WB415",
			flashBase:   0x40022000,
			crmBase:     0x40021000,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	case (top12 == 0x700 && nib16 == 0x3) || strings.Contains(id, "F413"):
		// Some F413/F415 share 0x7003xxxx PIDs; checking FAP_HL bit 26 is safe because bit 26 is reserved 0 on F413.
		return at32Layout{
			seriesLabel: "AT32F413/F415",
			flashBase:   0x40022000,
			crmBase:     0x40021000,
			usdBase:     0x1FFFF800,
			hasFapHL:    true,
		}
	default:
		return at32Layout{
			seriesLabel: "AT32F403A/F407",
			flashBase:   0x40022000,
			crmBase:     0x40021000,
			usdBase:     0x1FFFF800,
			hasFapHL:    false,
		}
	}
}

func enableAT32HICK(ctx context.Context, swd *dap.Client, crmBase uint32) error {
	const (
		crmHickStbl = 1 << 0
		crmHickEn   = 1 << 1
	)
	ctrl, err := swd.ReadMem32(ctx, crmBase)
	if err != nil {
		return fmt.Errorf("读取 AT32 CRM_CTRL (0x%08X) 失败: %w", crmBase, err)
	}
	if ctrl&crmHickStbl != 0 {
		return nil
	}
	if err := writeReg(ctx, swd, "AT32 CRM_CTRL", crmBase, ctrl|crmHickEn); err != nil {
		return err
	}
	dl := time.Now().Add(time.Second)
	for time.Now().Before(dl) {
		v, rerr := swd.ReadMem32(ctx, crmBase)
		if rerr != nil {
			return rerr
		}
		if v&crmHickStbl != 0 {
			return nil
		}
		time.Sleep(2 * time.Millisecond)
	}
	return fmt.Errorf("等待 AT32 内部高速时钟 HICK 稳定超时 (CRM_CTRL @ 0x%08X)", crmBase)
}

func readProtAT32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	layout := at32OptionLayout(chip)
	usdReg, err := swd.ReadMem32(ctx, layout.flashBase+0x1C) // FLASH_USD
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_USD (0x%08X) 失败: %w", layout.seriesLabel, layout.flashBase+0x1C, err)
	}
	epps0, err := swd.ReadMem32(ctx, layout.flashBase+0x20) // FLASH_EPPS0 (active-low: 0=protected)
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_EPPS0 (0x%08X) 失败: %w", layout.seriesLabel, layout.flashBase+0x20, err)
	}

	const (
		usdFap   = 1 << 1
		usdFapHL = 1 << 26
	)
	rdpLevel := 0
	if layout.hasFapHL && (usdReg&usdFapHL) != 0 && (usdReg&usdFap) != 0 {
		rdpLevel = 2
	} else if (usdReg & usdFap) != 0 {
		rdpLevel = 1
	}

	protectMask := ^epps0
	regs := map[string]string{
		"FLASH_USD":   fmt.Sprintf("0x%08X", usdReg),
		"FLASH_EPPS0": fmt.Sprintf("0x%08X", epps0),
	}
	var notice string
	wrpActive := protectMask != 0
	if layout.hasEppExt {
		epps1, rerr := swd.ReadMem32(ctx, layout.flashBase+0x2C) // FLASH_EPPS1
		if rerr != nil {
			return nil, fmt.Errorf("读取 %s FLASH_EPPS1 (0x%08X) 失败: %w", layout.seriesLabel, layout.flashBase+0x2C, rerr)
		}
		regs["FLASH_EPPS1"] = fmt.Sprintf("0x%08X", epps1)
		if (^epps1 & 0x7FFFFFFF) != 0 {
			wrpActive = true
		}
		notice = "AT32F435/F437：掩码位 0–31 覆盖前 32 个 4KB 扇区（EPPS0），「全片写保护/解除写保护」会同步操作扩展区 EPPS1。"
	}

	wrpText := formatMaskWRP(protectMask, 0xFFFFFFFF)
	if layout.hasEppExt && wrpActive && protectMask == 0 {
		wrpText = "扩展扇区写保护已开启 (EPPS1 非全 1)"
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("Artery %s USD (0x%08X / FLASH 0x%08X)", layout.seriesLabel, layout.usdBase, layout.flashBase),
		WRPStyle:       "mask",
		MaxSectorIndex: 31,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      wrpActive,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        wrpText,
		Notice:         notice,
		Registers:      regs,
	}, nil
}

func applyProtAT32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	layout := at32OptionLayout(chip)
	const (
		key1        = 0x45670123
		key2        = 0xCDEF89AB
		ctrlUSDPRGM = 1 << 4
		ctrlUSDERS  = 1 << 5
		ctrlERSTR   = 1 << 6
		ctrlOPLK    = 1 << 7
		ctrlUSDULKS = 1 << 9
		stsOBF      = 1 << 0
		stsPRGMERR  = 1 << 2
		stsEPPERR   = 1 << 4
		stsODF      = 1 << 5
		stsErrs     = stsPRGMERR | stsEPPERR

		fapDisabled uint8 = 0xA5
		fapLowLevel uint8 = 0xFF // Erased state enables FAP Low Level (never write 0xCC High Level!)
	)
	fUnlock := layout.flashBase + 0x04
	fUsdUnlock := layout.flashBase + 0x08
	fSts := layout.flashBase + 0x0C
	fCtrl := layout.flashBase + 0x10

	cur, err := readProtAT32(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return fmt.Errorf("目标 %s 芯片处于 FAP High Level (0xCC) 永久锁定状态，无法通过 SWD 解锁", layout.seriesLabel)
	}

	// Preserve current USD bytes: [0]=FAP, [1]=SSB, [2]=Data0, [3]=Data1, [4..7]=EPP0..3,
	// and on AT32F435/F437: [8]=EOPB0 (+0x10, default 0xFA -> bits[2:0]=010 384KB SRAM), [10..13]=EPP4..7 (+0x14..+0x1A).
	usdBytes := make([]uint8, 14)
	for i := range usdBytes {
		usdBytes[i] = 0xFF
	}
	usdBytes[0] = fapDisabled
	if layout.hasEopb0 {
		usdBytes[8] = 0xFA // ~0xFA=0x05 -> halfword 0x05FA (default 384KB SRAM / 256KB ZW)
	}

	if !cur.RDPActive {
		readCount := 8
		if layout.hasEppExt {
			readCount = 14
		}
		for i := 0; i < readCount; i++ {
			if hw, rerr := swd.ReadMem16(ctx, layout.usdBase+uint32(i*2)); rerr == nil {
				usdBytes[i] = uint8(hw & 0xFF)
			} else {
				swd.ClearStickyErrors(ctx)
				break
			}
		}
		// Never accidentally preserve an invalid/erased EOPB0=0xFF on F435/F437 when writing USD.
		if layout.hasEopb0 && usdBytes[8] == 0xFF {
			usdBytes[8] = 0xFA
		}
	} else {
		nwrp0 := ^cur.ProtectMask
		usdBytes[4] = uint8(nwrp0 & 0xFF)
		usdBytes[5] = uint8((nwrp0 >> 8) & 0xFF)
		usdBytes[6] = uint8((nwrp0 >> 16) & 0xFF)
		usdBytes[7] = uint8((nwrp0 >> 24) & 0xFF)
		if layout.hasEppExt {
			if epps1, rerr := swd.ReadMem32(ctx, layout.flashBase+0x2C); rerr == nil {
				usdBytes[10] = uint8(epps1 & 0xFF)
				usdBytes[11] = uint8((epps1 >> 8) & 0xFF)
				usdBytes[12] = uint8((epps1 >> 16) & 0xFF)
				usdBytes[13] = uint8((epps1 >> 24) & 0xFF)
			}
		}
	}

	// Determine target FAP byte (strictly forbid 0xCC High Level!)
	targetFAP := fapDisabled
	switch patch.RDP {
	case RDPModeLevel0:
		targetFAP = fapDisabled
	case RDPModeLevel1:
		targetFAP = fapLowLevel
	default:
		if cur.RDPActive {
			targetFAP = fapLowLevel
		}
	}
	usdBytes[0] = targetFAP

	// Determine target EPP0 (and EPP1 on F435/F437)
	protectMask := cur.ProtectMask
	var epp1Protect uint32
	if layout.hasEppExt {
		epp1Protect = ^(uint32(usdBytes[10]) | uint32(usdBytes[11])<<8 | uint32(usdBytes[12])<<16 | uint32(usdBytes[13])<<24)
	}
	switch patch.WRP {
	case WRPModeNone:
		protectMask = 0
		epp1Protect = 0
	case WRPModeAll:
		protectMask = 0xFFFFFFFF
		epp1Protect = 0x7FFFFFFF // Bit 31 of EPPS1 is reserved on AT32F435/F437
	case WRPModeMask:
		protectMask = patch.ProtectMask
	case WRPModeRange:
		var rerr error
		protectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, 31)
		if rerr != nil {
			return rerr
		}
	}
	nwrp0 := ^protectMask
	usdBytes[4] = uint8(nwrp0 & 0xFF)
	usdBytes[5] = uint8((nwrp0 >> 8) & 0xFF)
	usdBytes[6] = uint8((nwrp0 >> 16) & 0xFF)
	usdBytes[7] = uint8((nwrp0 >> 24) & 0xFF)
	if layout.hasEppExt {
		nwrp1 := ^epp1Protect
		usdBytes[10] = uint8(nwrp1 & 0xFF)
		usdBytes[11] = uint8((nwrp1 >> 8) & 0xFF)
		usdBytes[12] = uint8((nwrp1 >> 16) & 0xFF)
		usdBytes[13] = uint8((nwrp1 >> 24) & 0xFF)
	}

	// 1. Enable HICK clock (required by AT32 Flash controller before erase/program)
	if err := enableAT32HICK(ctx, swd, layout.crmBase); err != nil {
		return err
	}

	// 2. Unlock FLASH & USD
	ctrl, err := swd.ReadMem32(ctx, fCtrl)
	if err != nil {
		return err
	}
	if ctrl&ctrlOPLK != 0 {
		if err := writeReg(ctx, swd, "AT32 FLASH_UNLOCK", fUnlock, key1); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "AT32 FLASH_UNLOCK", fUnlock, key2); err != nil {
			return err
		}
	}
	if ctrl&ctrlUSDULKS == 0 {
		if err := writeReg(ctx, swd, "AT32 FLASH_USD_UNLOCK", fUsdUnlock, key1); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "AT32 FLASH_USD_UNLOCK", fUsdUnlock, key2); err != nil {
			return err
		}
		ctrl, err = swd.ReadMem32(ctx, fCtrl)
		if err != nil {
			return err
		}
		if ctrl&ctrlUSDULKS == 0 {
			return fmt.Errorf("解锁 %s FLASH_USD_UNLOCK (USDULKS) 失败", layout.seriesLabel)
		}
	}

	waitOBF := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, layout.seriesLabel+" USD", fSts, stsOBF, stsErrs, stsErrs|stsODF, stsODF, timeout)
	}
	if err := writeReg(ctx, swd, "AT32 FLASH_STS", fSts, stsErrs|stsODF); err != nil {
		return err
	}

	// 3. Erase USD area
	if err := writeReg(ctx, swd, "AT32 FLASH_CTRL(USDERS)", fCtrl, ctrlUSDULKS|ctrlUSDERS); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "AT32 FLASH_CTRL(ERSTR)", fCtrl, ctrlUSDULKS|ctrlUSDERS|ctrlERSTR); err != nil {
		return err
	}
	if err := waitOBF(25 * time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fCtrl, ctrlOPLK)
		return err
	}
	if err := writeReg(ctx, swd, "AT32 FLASH_CTRL", fCtrl, ctrlUSDULKS); err != nil {
		return err
	}

	programHalfword := func(idx int, b uint8, wait time.Duration) error {
		if b == 0xFF {
			return nil
		}
		hw := uint16(b) | (uint16(^b) << 8)
		if err := swd.WriteMem32(ctx, fCtrl, ctrlUSDULKS|ctrlUSDPRGM); err != nil {
			return err
		}
		if err := swd.WriteMem16(ctx, layout.usdBase+uint32(idx*2), hw); err != nil {
			swd.ClearStickyErrors(ctx)
			return fmt.Errorf("写入 %s USD 0x%08X 失败: %w", layout.seriesLabel, layout.usdBase+uint32(idx*2), err)
		}
		return waitOBF(wait)
	}

	// 4. Special AT32 FAP disable flow (Level 1 -> Level 0):
	//    Writing 0x5AA5 to USD[0] triggers hardware mass erase and immediate device reset on AT32,
	//    so on F435/F437 restore EOPB0 first, then write FAP=0xA5 last!
	if cur.RDPActive && patch.RDP == RDPModeLevel0 {
		if layout.hasEopb0 {
			if err := programHalfword(8, usdBytes[8], 5*time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCtrl, ctrlOPLK)
				return err
			}
		}
		if err := swd.WriteMem32(ctx, fCtrl, ctrlUSDULKS|ctrlUSDPRGM); err != nil {
			return err
		}
		hw := uint16(fapDisabled) | (uint16(^fapDisabled) << 8) // 0x5AA5
		if err := swd.WriteMem16(ctx, layout.usdBase, hw); err != nil {
			swd.ClearStickyErrors(ctx)
			return fmt.Errorf("写入 %s FAP 解锁密钥 (0x5AA5) 失败: %w", layout.seriesLabel, err)
		}
		// Mass erase on 4MB AT32F435/F437 can take up to 20s; ignore transient SWD drop if chip self-resets.
		_ = waitOBF(30 * time.Second)
		swd.ClearStickyErrors(ctx)
		_ = swd.ResetAndRun(ctx)
		return nil
	}

	// 5. Normal USD program flow (Level 0 -> Level 1 or WRP update)
	writeIndices := []int{0, 1, 2, 3, 4, 5, 6, 7}
	if layout.hasEppExt {
		writeIndices = append(writeIndices, 8, 10, 11, 12, 13)
	}
	for _, idx := range writeIndices {
		if err := programHalfword(idx, usdBytes[idx], 10*time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCtrl, ctrlOPLK)
			return err
		}
	}

	_ = swd.WriteMem32(ctx, fCtrl, ctrlOPLK)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 12. Nationstech / NSING N32 (N32G45x / N32G43x / N32L40x / N32G430 / N32G031)
//     CRITICAL: 32-bit WORD-ONLY Option-Byte writes (verified from NSING SDK!)
// ============================================================================

type n32Layout struct {
	seriesLabel string
	flashBase   uint32
	obBase      uint32 // 0x1FFFF800 (G45x/G43x/L40x/G430) or 0x1FFFF600 (G031/G03x/G003)
	wrpBits     uint32 // 32 (G45x/G43x/L40x) or 16 (G430/G031)
	userMaskOBR uint32 // OBR USER bitmask shifted into USER_RDP[23:16]
}

func n32OptionLayout(chip dap.TargetChipInfo) n32Layout {
	id := strings.ToUpper(chip.Family + " " + chip.Name)
	switch {
	case strings.Contains(id, "G031") || strings.Contains(id, "G030") || strings.Contains(id, "G003") || strings.Contains(id, "G03X"):
		return n32Layout{
			seriesLabel: "N32G03x",
			flashBase:   0x40022000,
			obBase:      0x1FFFF600,
			wrpBits:     16,
			userMaskOBR: 0x000000FC,
		}
	case strings.Contains(id, "G430"):
		return n32Layout{
			seriesLabel: "N32G430",
			flashBase:   0x40022000,
			obBase:      0x1FFFF800,
			wrpBits:     16,
			userMaskOBR: 0x000001FC,
		}
	case strings.Contains(id, "L40"):
		return n32Layout{
			seriesLabel: "N32L40x",
			flashBase:   0x40022000,
			obBase:      0x1FFFF800,
			wrpBits:     32,
			userMaskOBR: 0x0000001C,
		}
	case strings.Contains(id, "G43"):
		return n32Layout{
			seriesLabel: "N32G43x",
			flashBase:   0x40022000,
			obBase:      0x1FFFF800,
			wrpBits:     32,
			userMaskOBR: 0x0000001C,
		}
	default:
		return n32Layout{
			seriesLabel: "N32G45x",
			flashBase:   0x40022000,
			obBase:      0x1FFFF800,
			wrpBits:     32,
			userMaskOBR: 0x0000001C,
		}
	}
}

func readProtN32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	layout := n32OptionLayout(chip)
	obr, err := swd.ReadMem32(ctx, layout.flashBase+0x1C) // FLASH_OBR / FLASH_OB
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_OBR (0x%08X) 失败: %w", layout.seriesLabel, layout.flashBase+0x1C, err)
	}
	wrp, err := swd.ReadMem32(ctx, layout.flashBase+0x20) // FLASH_WRP (active-low: 0=protected)
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_WRP (0x%08X) 失败: %w", layout.seriesLabel, layout.flashBase+0x20, err)
	}

	const (
		obrRDPL1 = 1 << 1
		obrRDPL2 = 1 << 31
	)
	rdpLevel := 0
	if (obr & obrRDPL2) != 0 {
		rdpLevel = 2
	} else if (obr & obrRDPL1) != 0 {
		rdpLevel = 1
	}

	validMask := lowBits(layout.wrpBits)
	protectMask := (^wrp) & validMask

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("Nationstech %s Option Bytes (0x%08X / 32-bit WORD)", layout.seriesLabel, layout.obBase),
		WRPStyle:       "mask",
		MaxSectorIndex: layout.wrpBits - 1,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, validMask),
		Registers: map[string]string{
			"FLASH_OBR": fmt.Sprintf("0x%08X", obr),
			"FLASH_WRP": fmt.Sprintf("0x%08X", wrp),
		},
	}, nil
}

func applyProtN32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	layout := n32OptionLayout(chip)
	const (
		key1        = 0x45670123
		key2        = 0xCDEF89AB
		ctrlOPTPG   = 1 << 4
		ctrlOPTER   = 1 << 5
		ctrlSTART   = 1 << 6
		ctrlLOCK    = 1 << 7
		ctrlOPTWRE  = 1 << 9
		stsBUSY     = 1 << 0
		stsErrs     = (1 << 2) | (1 << 3) | (1 << 4) | (1 << 6) // PGERR | PVERR | WRPERR | EVERR
		stsEOP      = 1 << 5
		rdpL1Off    = uint32(0x000000A5)
		rdpL1On     = uint32(0x00000000) // Safe Level 1; NEVER write OB->RDP2 (0xFFFF33CC)!
	)
	fKey := layout.flashBase + 0x04
	fOptKey := layout.flashBase + 0x08
	fSts := layout.flashBase + 0x0C
	fCtrl := layout.flashBase + 0x10
	fObr := layout.flashBase + 0x1C

	cur, err := readProtN32(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return fmt.Errorf("目标 %s 芯片处于 RDP2 (0x33CC) 永久锁定状态，无法通过 SWD 解锁", layout.seriesLabel)
	}

	obr, err := swd.ReadMem32(ctx, fObr)
	if err != nil {
		return err
	}
	// Preserve existing USER option bits from OBR (bits [2..]) shifted into USER_RDP[23:16] as in NSING SDK:
	// usertmp = ((OBR_USER_MSK & FLASH->OBR) << 14), with upper unused bits set to 1 (0xFF).
	userByte := uint8(((obr & layout.userMaskOBR) >> 2) | (^uint32(layout.userMaskOBR >> 2) & 0xFF))
	dataWord := uint32(0xFFFFFFFF)
	if !cur.RDPActive {
		if w0, rerr := swd.ReadMem32(ctx, layout.obBase+0x00); rerr == nil && w0 != 0xFFFFFFFF {
			userByte = uint8((w0 >> 16) & 0xFF)
		} else {
			swd.ClearStickyErrors(ctx)
		}
		if w1, rerr := swd.ReadMem32(ctx, layout.obBase+0x04); rerr == nil {
			dataWord = w1
		} else {
			swd.ClearStickyErrors(ctx)
		}
	}

	validMask := lowBits(layout.wrpBits)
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

	rdpField := rdpL1Off
	switch patch.RDP {
	case RDPModeLevel0:
		rdpField = rdpL1Off
	case RDPModeLevel1:
		rdpField = rdpL1On
	default:
		if cur.RDPActive {
			rdpField = rdpL1On
		}
	}

	// N32 Option-Byte hardware computes the complement upper byte of each 16-bit slot automatically
	// when a 32-bit word is written:
	//   USER_RDP   = (uint32(userByte) << 16) | rdpField
	//   WRP1_WRP0  = (uint32(nwrp1) << 16) | uint32(nwrp0)
	//   WRP3_WRP2  = (uint32(nwrp3) << 16) | uint32(nwrp2)
	userRdpWord := (uint32(userByte) << 16) | rdpField
	nwrp := (^protectMask) | (^validMask)
	wrp0 := uint32(nwrp & 0xFF)
	wrp1 := uint32((nwrp >> 8) & 0xFF)
	wrp2 := uint32((nwrp >> 16) & 0xFF)
	wrp3 := uint32((nwrp >> 24) & 0xFF)

	// 1. Unlock FLASH->KEY & FLASH->OPTKEY
	ctrl, err := swd.ReadMem32(ctx, fCtrl)
	if err != nil {
		return err
	}
	if ctrl&ctrlLOCK != 0 {
		if err := writeReg(ctx, swd, "N32 FLASH_KEY", fKey, key1); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "N32 FLASH_KEY", fKey, key2); err != nil {
			return err
		}
	}
	if err := writeReg(ctx, swd, "N32 FLASH_OPTKEY", fOptKey, key1); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "N32 FLASH_OPTKEY", fOptKey, key2); err != nil {
		return err
	}
	ctrl, err = swd.ReadMem32(ctx, fCtrl)
	if err != nil {
		return err
	}
	if ctrl&ctrlOPTWRE == 0 {
		return fmt.Errorf("解锁 %s FLASH_OPTKEY (OPTWRE) 失败", layout.seriesLabel)
	}

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, layout.seriesLabel+" Option Bytes", fSts, stsBUSY, stsErrs, stsErrs|stsEOP, stsEOP, timeout)
	}
	if err := writeReg(ctx, swd, "N32 FLASH_STS", fSts, stsErrs|stsEOP); err != nil {
		return err
	}

	// 2. Erase Option Bytes
	if err := writeReg(ctx, swd, "N32 FLASH_CTRL(OPTER)", fCtrl, ctrlOPTWRE|ctrlOPTER); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "N32 FLASH_CTRL(START)", fCtrl, ctrlOPTWRE|ctrlOPTER|ctrlSTART); err != nil {
		return err
	}
	if err := waitBSY(20 * time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fCtrl, ctrlLOCK)
		return err
	}
	if err := writeReg(ctx, swd, "N32 FLASH_CTRL", fCtrl, ctrlOPTWRE); err != nil {
		return err
	}

	progWord := func(offset uint32, val uint32, timeout time.Duration) error {
		if err := writeReg(ctx, swd, "N32 FLASH_STS", fSts, stsErrs|stsEOP); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "N32 FLASH_CTRL(OPTPG)", fCtrl, ctrlOPTWRE|ctrlOPTPG); err != nil {
			return err
		}
		if err := swd.WriteMem32(ctx, layout.obBase+offset, val); err != nil {
			swd.ClearStickyErrors(ctx)
			return fmt.Errorf("写入 %s 32 位选项字节 0x%08X=0x%08X 失败: %w", layout.seriesLabel, layout.obBase+offset, val, err)
		}
		return waitBSY(timeout)
	}

	// 3. Program 32-bit WORD-aligned Option Bytes (NEVER write OB->RDP2 @ +0x10!)
	if err := progWord(0x00, userRdpWord, 25*time.Second); err != nil {
		_ = swd.WriteMem32(context.Background(), fCtrl, ctrlLOCK)
		return err
	}
	if dataWord != 0xFFFFFFFF {
		d0 := dataWord & 0xFF
		d1 := (dataWord >> 16) & 0xFF
		if d0 != 0xFF || d1 != 0xFF {
			if err := progWord(0x04, (d1<<16)|d0, 5*time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCtrl, ctrlLOCK)
				return err
			}
		}
	}
	if wrp0 != 0xFF || wrp1 != 0xFF {
		if err := progWord(0x08, (wrp1<<16)|wrp0, 5*time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCtrl, ctrlLOCK)
			return err
		}
	}
	if layout.wrpBits > 16 && (wrp2 != 0xFF || wrp3 != 0xFF) {
		if err := progWord(0x0C, (wrp3<<16)|wrp2, 5*time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCtrl, ctrlLOCK)
			return err
		}
	}

	_ = swd.WriteMem32(ctx, fCtrl, ctrlLOCK)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 13. HKMicrochip HK32 (HK32F030M per-byte OPTER, HK32F030, HK32F103)
//     Verified from hk32f030m_flash.c/.h and hk32f0xx_flash.c
// ============================================================================

type hk32Variant int

const (
	hk32VarF103 hk32Variant = iota
	hk32VarF030
	hk32VarF030M
)

func detectHK32Variant(chip dap.TargetChipInfo) hk32Variant {
	id := strings.ToUpper(chip.Family + " " + chip.Name)
	switch {
	case strings.Contains(id, "F030M"):
		return hk32VarF030M
	case strings.Contains(id, "F030") || strings.Contains(id, "F0"):
		return hk32VarF030
	default:
		return hk32VarF103
	}
}

func readProtHK32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	variant := detectHK32Variant(chip)
	obr, err := swd.ReadMem32(ctx, 0x4002201C)
	if err != nil {
		return nil, fmt.Errorf("读取 HK32 FLASH_OBR (0x4002201C) 失败: %w", err)
	}
	nwrp, err := swd.ReadMem32(ctx, 0x40022020)
	if err != nil {
		return nil, fmt.Errorf("读取 HK32 FLASH_WRPR (0x40022020) 失败: %w", err)
	}

	rdpLevel := 0
	label := "HK32F103"
	switch variant {
	case hk32VarF030M:
		label = "HK32F030M (按字节擦写 OPTER)"
		switch (obr >> 1) & 0x03 {
		case 0:
			rdpLevel = 0
		case 3:
			rdpLevel = 2
		default:
			rdpLevel = 1
		}
	case hk32VarF030:
		label = "HK32F030"
		switch (obr >> 1) & 0x03 {
		case 0:
			rdpLevel = 0
		case 3:
			rdpLevel = 2
		default:
			rdpLevel = 1
		}
	default:
		if (obr & (1 << 1)) != 0 {
			rdpLevel = 1
		}
	}

	protectMask := ^nwrp
	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("HKMicrochip %s Option Bytes (0x1FFFF800)", label),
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

func applyProtHK32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	variant := detectHK32Variant(chip)
	if variant != hk32VarF030M {
		// HK32F030 & HK32F103 follow standard STM32F0 (0xAA) / STM32F1 (0xA5) whole-OB erase & halfword program.
		mapped := chip
		if variant == hk32VarF030 {
			mapped.Family = "STM32F0"
		} else {
			mapped.Family = "STM32F1"
		}
		return applyProtSTM32F1(ctx, swd, mapped, patch)
	}

	// HK32F030M dedicated per-byte OPTER path (verified from hk32f030m_flash.c):
	// Each OB byte MUST be erased with FLASH->AR = addr; FLASH->CR |= OPTER | STRT;
	// Level 0 = 0xAA, Level 1 = 0xBB (NEVER write 0xCC Level 2!).
	const (
		fBase       = 0x40022000
		fKeyr       = fBase + 0x04
		fOptKeyr    = fBase + 0x08
		fSr         = fBase + 0x0C
		fCr         = fBase + 0x10
		fAr         = fBase + 0x14
		obRdpAddr   = 0x1FFFF800
		obWrpAddr   = 0x1FFFF808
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

	cur, err := readProtHK32(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标 HK32F030M 处于 RDP Level 2 (0xCC) 永久锁定状态，无法通过 SWD 解锁")
	}

	// 1. Unlock FLASH_KEYR & FLASH_OPTKEYR
	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if cr&crLOCK != 0 {
		if err := writeReg(ctx, swd, "HK32 FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "HK32 FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return err
		}
	}
	if err := writeReg(ctx, swd, "HK32 FLASH_OPTKEYR", fOptKeyr, 0x45670123); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "HK32 FLASH_OPTKEYR", fOptKeyr, 0xCDEF89AB); err != nil {
		return err
	}
	cr, err = swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if cr&crOPTWRE == 0 {
		return errors.New("解锁 HK32F030M FLASH_OPTKEYR (OPTWRE) 失败")
	}

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "HK32F030M Option Bytes", fSr, srBSY, srErrs, srErrs|srEOP, srEOP, timeout)
	}
	eraseByte := func(addr uint32) error {
		if err := writeReg(ctx, swd, "HK32 FLASH_SR", fSr, srErrs|srEOP); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "HK32 FLASH_CR(OPTER)", fCr, crOPTWRE|crOPTER); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "HK32 FLASH_AR", fAr, addr); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "HK32 FLASH_CR(STRT)", fCr, crOPTWRE|crOPTER|crSTRT); err != nil {
			return err
		}
		if err := waitBSY(15 * time.Second); err != nil {
			return err
		}
		return writeReg(ctx, swd, "HK32 FLASH_CR", fCr, crOPTWRE)
	}
	programHW := func(addr uint32, b uint8, timeout time.Duration) error {
		hw := uint16(b) | (uint16(^b) << 8)
		if err := writeReg(ctx, swd, "HK32 FLASH_SR", fSr, srErrs|srEOP); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "HK32 FLASH_CR(OPTPG)", fCr, crOPTWRE|crOPTPG); err != nil {
			return err
		}
		if err := swd.WriteMem16(ctx, addr, hw); err != nil {
			swd.ClearStickyErrors(ctx)
			return fmt.Errorf("写入 HK32F030M 选项字节 0x%08X 失败: %w", addr, err)
		}
		if err := waitBSY(timeout); err != nil {
			return err
		}
		return writeReg(ctx, swd, "HK32 FLASH_CR", fCr, crOPTWRE)
	}

	// 2. Apply WRP update (erase WRP bytes 0x1FFFF808..0x1FFFF80F individually, then program WRP0..3)
	if patch.WRP != WRPModeKeep {
		protectMask := cur.ProtectMask
		switch patch.WRP {
		case WRPModeNone:
			protectMask = 0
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
		for off := uint32(0); off < 8; off++ {
			if err := eraseByte(obWrpAddr + off); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, crLOCK)
				return err
			}
		}
		nwrp := ^protectMask
		for i := uint32(0); i < 4; i++ {
			b := uint8((nwrp >> (i * 8)) & 0xFF)
			if b == 0xFF {
				continue
			}
			if err := programHW(obWrpAddr+i*2, b, 5*time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, crLOCK)
				return err
			}
		}
	}

	// 3. Apply RDP update (erase 0x1FFFF800 & 0x1FFFF801, then write 0xAA Level 0 or 0xBB Level 1)
	if patch.RDP != RDPModeKeep {
		rdpByte := uint8(0xAA)
		if patch.RDP == RDPModeLevel1 {
			rdpByte = 0xBB // Safe HK32F030M Level 1 (NEVER 0xCC!)
		}
		for off := uint32(0); off < 2; off++ {
			if err := eraseByte(obRdpAddr + off); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, crLOCK)
				return err
			}
		}
		if err := programHW(obRdpAddr, rdpByte, 20*time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCr, crLOCK)
			return err
		}
	}

	_ = swd.WriteMem32(ctx, fCr, crOPTWRE|crOBLLaunch)
	swd.ClearStickyErrors(ctx)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 14. MindMotion MM32 (MM32F103 / F031 / L0 / F3270 / F0140 / SPIN)
//     Verified from MindMotion official DFP reg_flash.h & Black Magic Probe
// ============================================================================

func isMM32ProtectAreaVariant(chip dap.TargetChipInfo) bool {
	id := strings.ToUpper(chip.Family + " " + chip.Name)
	return strings.Contains(id, "SPIN") || strings.Contains(id, "F014")
}

func readProtMM32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	obr, err := swd.ReadMem32(ctx, 0x4002201C)
	if err != nil {
		return nil, fmt.Errorf("读取 MM32 FLASH_OBR (0x4002201C) 失败: %w", err)
	}
	nwrp, err := swd.ReadMem32(ctx, 0x40022020)
	if err != nil {
		return nil, fmt.Errorf("读取 MM32 FLASH_WRPR (0x40022020) 失败: %w", err)
	}
	regs := map[string]string{
		"FLASH_OBR":  fmt.Sprintf("0x%08X", obr),
		"FLASH_WRPR": fmt.Sprintf("0x%08X", nwrp),
	}

	protectAreaVariant := isMM32ProtectAreaVariant(chip)
	rdpLevel := 0
	var notice string
	if protectAreaVariant {
		// On MM32SPIN0x / MM32F0140, FLASH_OBR omits RDPRT; read protection uses PROTECT_BASE @ 0x1FFE0000.
		if prot0, perr := swd.ReadMem32(ctx, 0x1FFE0000); perr == nil {
			regs["PROTECT_0"] = fmt.Sprintf("0x%08X", prot0)
			if prot0 != 0xFFFFFFFF && prot0 != 0x00000000 {
				rdpLevel = 1
			}
		} else {
			swd.ClearStickyErrors(ctx)
		}
		notice = "MM32SPIN/F0140 系列支持通过 0x1FFFF808 直接配置扇区写保护 (WRPR)；其读保护区位于 0x1FFE0000，建议使用原厂 MM32-Program 或自定义保护配置以防误锁。"
	} else if (obr & (1 << 1)) != 0 {
		rdpLevel = 1
	}

	protectMask := ^nwrp
	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("MindMotion %s Option Bytes (0x1FFFF800 / FLASH_OBR)", chip.Family),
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
		Notice:         notice,
		Registers:      regs,
	}, nil
}

func applyProtMM32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	if isMM32ProtectAreaVariant(chip) && patch.RDP != RDPModeKeep {
		return fmt.Errorf("安全拦截：%s 读保护使用独立的 0x1FFE0000 保护块（非标准 OB->RDP），为避免芯片锁死，已拒绝自动修改读保护；扇区写保护 (WRP) 可正常设置，或通过 JSON 自定义配置控制", chip.Name)
	}
	// Classic MM32F103 / MM32F031 / MM32L0 / MM32F3270 use standard 0x40022000 + 0x1FFFF800 halfwords
	// with RDP Level 0 = 0x5AA5 (0xA5), Level 1 = 0xFF00 (0x00), and our WriteMem16 already broadcasts both 16-bit lanes for MM32L0!
	mapped := chip
	mapped.Family = "STM32F1"
	return applyProtSTM32F1(ctx, swd, mapped, patch)
}

// ============================================================================
// 15. HDSC / XHSC HC32F460 / HC32F4A0 (Cortex-M4, CM_EFM @ 0x40010400)
//     Verified from HDSC.HC32F460.1.0.11.pack (HC32F460.h)
// ============================================================================

func readProtHC32M4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	const (
		efmBase   = 0x40010400
		efmFaprt  = efmBase + 0x00
		efmFwmc   = efmBase + 0x0C
		efmFsr    = efmBase + 0x10
		efmFpmtsw = efmBase + 0x20
		efmFpmtew = efmBase + 0x24
	)
	faprt, err := swd.ReadMem32(ctx, efmFaprt)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 EFM_FAPRT (0x%08X) 失败: %w", efmFaprt, err)
	}
	fwmc, err := swd.ReadMem32(ctx, efmFwmc)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 EFM_FWMC (0x%08X) 失败: %w", efmFwmc, err)
	}
	fsr, err := swd.ReadMem32(ctx, efmFsr)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 EFM_FSR (0x%08X) 失败: %w", efmFsr, err)
	}
	swVal, err := swd.ReadMem32(ctx, efmFpmtsw)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 EFM_FPMTSW (0x%08X) 失败: %w", efmFpmtsw, err)
	}
	ewVal, err := swd.ReadMem32(ctx, efmFpmtew)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 EFM_FPMTEW (0x%08X) 失败: %w", efmFpmtew, err)
	}

	flashKB := chip.FlashSizeKB
	if flashKB == 0 {
		if strings.Contains(strings.ToUpper(chip.Name+chip.Family), "4A0") {
			flashKB = 2048
		} else {
			flashKB = 512
		}
	}
	const sectorSize = uint32(8192) // 8KB sectors on HC32F460 / HC32F4A0
	maxSector := max(flashKB/8, 1) - 1

	addrMask := uint32(0x001FFFFF)
	if flashKB <= 512 {
		addrMask = 0x0007FFFF // 19-bit window on HC32F460
	}
	startAddr := swVal & addrMask
	endAddr := ewVal & addrMask

	wrpActive := endAddr > startAddr
	startSec := -1
	endSec := -1
	wrpText := "未开启窗口写保护 (FPMTSW == FPMTEW)"
	if wrpActive {
		startSec = int(startAddr / sectorSize)
		endSec = int((endAddr - 1) / sectorSize)
		wrpText = fmt.Sprintf("窗口写保护已开启：扇区 %d–%d (0x%06X..0x%06X, 每扇区 8KB)", startSec, endSec, startAddr, endAddr)
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("HDSC %s EFM 写保护窗口 (0x40010400 FPMTSW/FPMTEW)", chip.Family),
		WRPStyle:       "range",
		MaxSectorIndex: maxSector,
		RDPLevel:       0,
		RDPActive:      false,
		RDPText:        "未开启（HC32F4 无可逆 SWD 读保护寄存器；安全锁位于扇区 0 ICG 或一次性 OTP）",
		WRPActive:      wrpActive,
		StartSector:    startSec,
		EndSector:      endSec,
		WRPText:        wrpText,
		Notice:         "HC32F460/F4A0 支持安全可逆的 EFM 窗口写保护 (FPMTSW/FPMTEW)；读保护涉及扇区 0 ICG (0x00000400) 或一次性 OTP (HC32F460_otp.FLM)，本工具已阻止误写 OTP 防止永久锁死 SWD。",
		Registers: map[string]string{
			"EFM_FAPRT":  fmt.Sprintf("0x%08X", faprt),
			"EFM_FWMC":   fmt.Sprintf("0x%08X", fwmc),
			"EFM_FSR":    fmt.Sprintf("0x%08X", fsr),
			"EFM_FPMTSW": fmt.Sprintf("0x%08X", swVal),
			"EFM_FPMTEW": fmt.Sprintf("0x%08X", ewVal),
		},
	}, nil
}

func applyProtHC32M4(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	if patch.RDP != RDPModeKeep {
		return fmt.Errorf("安全拦截：%s (HC32F4) 没有类似 STM32 的可逆 SWD 读保护寄存器，其安全保护位于一次性 OTP (0x03000C00) 或扇区 0 ICG (0x00000400)，为防止永久锁死芯片已禁止直接修改读保护（扇区写保护 FPMTSW/FPMTEW 可正常配置）", chip.Name)
	}
	if patch.WRP == WRPModeKeep {
		return nil
	}

	const (
		efmBase   = 0x40010400
		efmFaprt  = efmBase + 0x00
		efmFpmtsw = efmBase + 0x20
		efmFpmtew = efmBase + 0x24
		sectorSz  = uint32(8192)
	)
	cur, err := readProtHC32M4(ctx, swd, chip)
	if err != nil {
		return err
	}

	var startAddr, endAddr uint32
	switch patch.WRP {
	case WRPModeNone:
		startAddr, endAddr = 0, 0
	case WRPModeAll:
		startAddr = 0
		endAddr = (cur.MaxSectorIndex + 1) * sectorSz
	case WRPModeRange:
		if patch.StartSector > patch.EndSector {
			return fmt.Errorf("写保护起始扇区 (%d) 不能大于结束扇区 (%d)", patch.StartSector, patch.EndSector)
		}
		if patch.EndSector > cur.MaxSectorIndex {
			return fmt.Errorf("写保护扇区范围 %d–%d 超出芯片最大扇区号 %d", patch.StartSector, patch.EndSector, cur.MaxSectorIndex)
		}
		startAddr = patch.StartSector * sectorSz
		endAddr = (patch.EndSector + 1) * sectorSz
	case WRPModeMask:
		spans := bitMaskToDisjointSpans(patch.ProtectMask)
		if len(spans) == 0 {
			startAddr, endAddr = 0, 0
		} else if len(spans) > 1 {
			return fmt.Errorf("HC32F4 EFM 窗口寄存器 (FPMTSW/FPMTEW) 仅支持单段连续扇区范围，掩码 0x%08X 包含 %d 段，请改用区间模式", patch.ProtectMask, len(spans))
		} else {
			if spans[0][1] > cur.MaxSectorIndex {
				return fmt.Errorf("写保护扇区 %d 超出芯片最大扇区号 %d", spans[0][1], cur.MaxSectorIndex)
			}
			startAddr = spans[0][0] * sectorSz
			endAddr = (spans[0][1] + 1) * sectorSz
		}
	}

	// Unlock EFM registers via FAPRT = 0x0123 -> 0x3210
	if err := writeReg(ctx, swd, "HC32 EFM_FAPRT(1)", efmFaprt, 0x0123); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "HC32 EFM_FAPRT(2)", efmFaprt, 0x3210); err != nil {
		return err
	}
	faprt, err := swd.ReadMem32(ctx, efmFaprt)
	if err != nil {
		return err
	}
	if (faprt & 1) == 0 {
		return errors.New("解锁 HC32 EFM_FAPRT 失败")
	}

	defer func() {
		_ = swd.WriteMem32(context.Background(), efmFaprt, 0x0000)
	}()

	if err := writeReg(ctx, swd, "HC32 EFM_FPMTSW", efmFpmtsw, startAddr); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "HC32 EFM_FPMTEW", efmFpmtew, endAddr); err != nil {
		return err
	}
	return nil
}

// ============================================================================
// 16. HDSC / XHSC HC32 Cortex-M0+ (HC32L13x / L19x / F003 / F005 / F030 / L110)
//     Verified from HDSC.HC32L136.1.0.1.pack & Black Magic Probe hc32l110.c
// ============================================================================

func readProtHC32M0(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	const (
		flashBase  = 0x40020000
		flashCr    = flashBase + 0x20
		flashSlock = flashBase + 0x30
	)
	cr, err := swd.ReadMem32(ctx, flashCr)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 M0P_FLASH->CR (0x%08X) 失败: %w", flashCr, err)
	}
	slock, err := swd.ReadMem32(ctx, flashSlock)
	if err != nil {
		return nil, fmt.Errorf("读取 HC32 M0P_FLASH->SLOCK (0x%08X) 失败: %w", flashSlock, err)
	}

	groups := uint32(32)
	if strings.Contains(strings.ToUpper(chip.Name+chip.Family), "L110") ||
		(chip.FlashSizeKB > 0 && chip.FlashSizeKB <= 32) {
		groups = 16
	}
	validMask := lowBits(groups)
	// On HC32 M0P_FLASH, SLOCK bit=1 means UNLOCKED, bit=0 means LOCKED (volatile; resets to 0 on reset).
	protectMask := (^slock) & validMask

	wrpText := "运行期 SLOCK 已全部解锁 (0x00000000)"
	if protectMask == validMask {
		wrpText = fmt.Sprintf("运行期 SLOCK 全片写保护 (掩码 0x%08X · 复位默认锁定，烧录算法会自动临时解锁)", protectMask)
	} else if protectMask != 0 {
		wrpText = "运行期 SLOCK " + formatMaskWRP(protectMask, validMask)
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("HDSC %s M0P_FLASH BYPASS/SLOCK (0x40020000)", chip.Family),
		WRPStyle:       "mask",
		MaxSectorIndex: groups - 1,
		RDPLevel:       0,
		RDPActive:      false,
		RDPText:        "未锁定 SWD（HC32 M0+ 读锁会关闭 SWD 需串口 ISP 恢复）",
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        wrpText,
		Notice:         "HC32 Cortex-M0+ 支持通过 BYPASS (0x5A5A→0xA5A5) 安全配置运行期扇区锁 SLOCK；SWD 芯片级加密锁定后需用官方串口 ISP 全片擦除解锁，已安全拦截防止误锁。",
		Registers: map[string]string{
			"FLASH_CR":    fmt.Sprintf("0x%08X", cr),
			"FLASH_SLOCK": fmt.Sprintf("0x%08X", slock),
		},
	}, nil
}

func applyProtHC32M0(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	if patch.RDP != RDPModeKeep {
		return fmt.Errorf("安全拦截：%s (HC32 M0+) 的芯片级读保护会直接禁用 SWD 调试接口且必须通过串口 ISP 全片擦除才能解锁，已禁止通过 SWD 写入；运行期扇区写保护 (SLOCK) 可正常设置", chip.Name)
	}
	if patch.WRP == WRPModeKeep {
		return nil
	}

	const (
		flashBase   = 0x40020000
		flashBypass = flashBase + 0x2C
		flashSlock  = flashBase + 0x30
	)
	cur, err := readProtHC32M0(ctx, swd, chip)
	if err != nil {
		return err
	}
	validMask := lowBits(cur.MaxSectorIndex + 1)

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

	// HC32 M0P_FLASH requires 0x5A5A -> 0xA5A5 to BYPASS immediately before writing SLOCK (no intervening bus writes).
	if err := writeReg(ctx, swd, "HC32 FLASH_BYPASS(1)", flashBypass, 0x5A5A); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "HC32 FLASH_BYPASS(2)", flashBypass, 0xA5A5); err != nil {
		return err
	}
	unlockMask := (^protectMask) & validMask
	return writeReg(ctx, swd, "HC32 FLASH_SLOCK", flashSlock, unlockMask)
}

// ============================================================================
// 17. AGM Micro (ARM Cortex-M4F AGM32PF100/PF200 & RISC-V/FPGA AG32VF303/407)
//     Safe inspection + custom JSON profile / *_OPT.FLM guidance (never guesses!)
// ============================================================================

func isAGMRiscV(chip dap.TargetChipInfo) bool {
	id := strings.ToUpper(chip.Family + " " + chip.Name + " " + chip.CoreName)
	return strings.Contains(id, "AG32VF") || strings.Contains(id, "RISC-V")
}

func readProtAGM32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	if isAGMRiscV(chip) {
		return &ProtectionStatus{
			Supported:  false,
			Controller: "AGM AG32VF (RISC-V RV32IMAC + FPGA 异构芯片)",
			WRPStyle:   "flm",
			RDPText:    "AG32VF 为 RISC-V + FPGA 架构，不支持 ARM Cortex-M SWD 选项字节寄存器",
			WRPText:    "请使用 AGM 官方 Supra / PlatformIO 工具或自定义保护配置文件",
			Notice:     "已识别为 RISC-V 异构型号 AG32VF303/AG32VF407，为防止误操作已屏蔽 ARM SWD 选项字节写入。",
		}, nil
	}
	return &ProtectionStatus{
		Supported:  false,
		Controller: fmt.Sprintf("AGM Micro %s (ARM Cortex-M4F · 支持自定义 JSON 保护配置或 *_OPT.FLM)", chip.Name),
		WRPStyle:   "flm",
		RDPText:    "未公开原生选项字节寄存器映射（支持放入 protections/*.json 或导入原厂 *_OPT.FLM）",
		WRPText:    "需通过自定义 JSON 保护配置或原厂 *_OPT.FLM 算法读写",
		Notice:     "AGM32PF100/PF200 已被识别（DEV_ID=0x601/0x602），因厂商未公开选项字节寄存器规范，为保证安全不盲写 STM32 寄存器；可在算法目录 protections/ 中添加 JSON 配置或导入原厂 *_OPT.FLM。",
	}, nil
}

func applyProtAGM32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	if isAGMRiscV(chip) {
		return fmt.Errorf("芯片 %s 为 AGM RISC-V + FPGA 架构，无法使用 ARM Cortex-M SWD 选项字节驱动，请改用 AGM 官方 Supra / PlatformIO 工具", chip.Name)
	}
	return fmt.Errorf("芯片 %s 未公开经过核验的选项字节寄存器规范，已安全拒绝盲写；请导入原厂 *_OPT.FLM 或在算法目录 protections/ 中配置 JSON 保护脚本", chip.Name)
}
