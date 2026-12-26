package flasher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
)

// computeRangeWRPRegs maps a ProtectionPatch onto STM32C0/G0/G4/L4/WL/WB/L5/U5 WRP1AR/1BR/2AR/2BR registers.
// When geo.hasWRPLock is true (STM32U5), bit 31 (UNLOCK) is ALWAYS set so a region is never permanently locked.
func computeRangeWRPRegs(
	family string,
	geo g4Geometry,
	maxSectorIndex uint32,
	patch ProtectionPatch,
) (wrp1a, wrp1b, wrp2a, wrp2b uint32, err error) {
	unlockBit := uint32(0)
	if geo.hasWRPLock {
		unlockBit = 1 << 31
	}
	disabledReg := geo.fieldMask | unlockBit // STRT = max > END = 0 -> disabled
	encodeSpan := func(s, e uint32) uint32 {
		return unlockBit | ((e & geo.fieldMask) << 16) | (s & geo.fieldMask)
	}

	dualBank, pagesPerBank := geo.dualBank, geo.pagesPerBank
	wrp1a, wrp1b = disabledReg, disabledReg
	wrp2a, wrp2b = disabledReg, disabledReg

	switch patch.WRP {
	case WRPModeNone:
		return wrp1a, wrp1b, wrp2a, wrp2b, nil
	case WRPModeAll:
		wrp1a = encodeSpan(0, pagesPerBank-1)
		if dualBank {
			wrp2a = encodeSpan(0, pagesPerBank-1)
		}
		return wrp1a, wrp1b, wrp2a, wrp2b, nil
	case WRPModeRange:
		if patch.StartSector > patch.EndSector {
			return 0, 0, 0, 0, fmt.Errorf("写保护起始页 (%d) 不能大于结束页 (%d)", patch.StartSector, patch.EndSector)
		}
		if patch.EndSector > maxSectorIndex {
			return 0, 0, 0, 0, fmt.Errorf("写保护页范围 %d–%d 超出芯片最大页号 %d", patch.StartSector, patch.EndSector, maxSectorIndex)
		}
		if patch.EndSector < pagesPerBank {
			wrp1a = encodeSpan(patch.StartSector, patch.EndSector)
		} else if dualBank && patch.StartSector >= pagesPerBank {
			wrp2a = encodeSpan(patch.StartSector-pagesPerBank, patch.EndSector-pagesPerBank)
		} else if dualBank {
			wrp1a = encodeSpan(patch.StartSector, pagesPerBank-1)
			wrp2a = encodeSpan(0, patch.EndSector-pagesPerBank)
		}
		return wrp1a, wrp1b, wrp2a, wrp2b, nil
	case WRPModeMask:
		var b1Spans, b2Spans [][2]uint32
		for _, sp := range bitMaskToDisjointSpans(patch.ProtectMask) {
			if sp[1] > maxSectorIndex {
				return 0, 0, 0, 0, fmt.Errorf("写保护掩码 0x%08X 中的页 %d 超出芯片最大页号 %d", patch.ProtectMask, sp[1], maxSectorIndex)
			}
			if sp[1] < pagesPerBank {
				b1Spans = append(b1Spans, sp)
			} else if dualBank && sp[0] >= pagesPerBank {
				b2Spans = append(b2Spans, [2]uint32{sp[0] - pagesPerBank, sp[1] - pagesPerBank})
			} else if dualBank {
				b1Spans = append(b1Spans, [2]uint32{sp[0], pagesPerBank - 1})
				b2Spans = append(b2Spans, [2]uint32{0, sp[1] - pagesPerBank})
			}
		}
		bank1Slots := []*uint32{&wrp1a, &wrp1b}
		if geo.allWRP {
			bank1Slots = append(bank1Slots, &wrp2a, &wrp2b)
		}
		if len(b1Spans) > len(bank1Slots) || len(b2Spans) > 2 {
			return 0, 0, 0, 0, fmt.Errorf("%s 写保护区间过多：掩码 0x%08X 需要 Bank1 %d 段 / Bank2 %d 段，硬件最多支持 %d / 2 段，请改用区间模式或减少分段",
				family, patch.ProtectMask, len(b1Spans), len(b2Spans), len(bank1Slots))
		}
		for i, sp := range b1Spans {
			*bank1Slots[i] = encodeSpan(sp[0], sp[1])
		}
		for i, sp := range b2Spans {
			*[]*uint32{&wrp2a, &wrp2b}[i] = encodeSpan(sp[0], sp[1])
		}
		return wrp1a, wrp1b, wrp2a, wrp2b, nil
	default:
		return wrp1a, wrp1b, wrp2a, wrp2b, nil
	}
}

// ============================================================================
// 8. STM32L0 (FLASH_OPTR @ 0x4002201C, WRPR @ 0x40022020, WRPR2 @ 0x40022080,
//    complementary 32-bit Option-Byte NVM words @ 0x1FF80000..0x1FF80010)
// ============================================================================

func readProtSTM32L0(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	const (
		fBase  = 0x40022000
		fOptr  = fBase + 0x1C
		fWrpr  = fBase + 0x20
		fWrpr2 = fBase + 0x80
		wprMod = 1 << 8
	)
	optr, err := swd.ReadMem32(ctx, fOptr)
	if err != nil {
		return nil, fmt.Errorf("读取 STM32L0 FLASH_OPTR (0x%08X) 失败: %w", fOptr, err)
	}
	wrpr1, err := swd.ReadMem32(ctx, fWrpr)
	if err != nil {
		return nil, fmt.Errorf("读取 STM32L0 FLASH_WRPR (0x%08X) 失败: %w", fWrpr, err)
	}

	layout := stm32L0Layout(chip)
	var wrpr2 uint32
	regs := map[string]string{
		"FLASH_OPTR": fmt.Sprintf("0x%08X (RDP=0x%02X)", optr, uint8(optr&0xFF)),
		"FLASH_WRPR": fmt.Sprintf("0x%08X", wrpr1),
	}
	if layout.hasWRPR2 {
		wrpr2, err = swd.ReadMem32(ctx, fWrpr2)
		if err != nil {
			return nil, fmt.Errorf("读取 STM32L0 FLASH_WRPR2 (0x%08X) 失败: %w", fWrpr2, err)
		}
		regs["FLASH_WRPR2"] = fmt.Sprintf("0x%08X", wrpr2)
	}

	rdpByte := uint8(optr & 0xFF)
	rdpLevel := 1
	switch rdpByte {
	case 0xAA:
		rdpLevel = 0
	case 0xCC:
		rdpLevel = 2
	}

	protectMask := layout.protectedMask(wrpr1, wrpr2)
	validMask := layout.validMask()
	notice := layout.note
	if optr&wprMod != 0 {
		notice = strings.TrimSpace(notice + " WPRMOD=1：芯片处于 PCROP 保护模式，本工具不支持修改写保护位。")
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     "STM32L0 Option Bytes (0x1FF80000 / FLASH_OPTR)",
		WRPStyle:       "mask",
		MaxSectorIndex: layout.groups - 1,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatRDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        formatMaskWRP(protectMask, validMask),
		Notice:         notice,
		Registers:      regs,
	}, nil
}

func applyProtSTM32L0(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	const (
		fBase       = 0x40022000
		fPecr       = fBase + 0x04
		fPeKeyr     = fBase + 0x0C
		fOptKeyr    = fBase + 0x14
		fSr         = fBase + 0x18
		fOptr       = fBase + 0x1C
		obBase      = 0x1FF80000
		pecrPELock  = 1 << 0
		pecrOptLock = 1 << 2
		pecrOBL     = 1 << 18
		srBSY       = 1 << 0
		srEOP       = 1 << 1
		srErrs      = 0x00032F00 // WRPERR|PGAERR|SIZERR|OPTVERR|RDERR|NOTZEROERR|FWWERR
		wprMod      = 1 << 8
	)
	cur, err := readProtSTM32L0(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久锁定状态")
	}
	optr, err := swd.ReadMem32(ctx, fOptr)
	if err != nil {
		return err
	}
	if optr&wprMod != 0 && patch.WRP != WRPModeKeep {
		return errors.New("芯片处于 PCROP 模式 (WPRMOD=1)，修改写保护位可能导致代码区不可读取，已拒绝")
	}

	layout := stm32L0Layout(chip)
	validMask := layout.validMask()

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

	// 1. Unlock FLASH_PECR (PEKEYR -> OPTKEYR)
	pecr, err := swd.ReadMem32(ctx, fPecr)
	if err != nil {
		return err
	}
	if pecr&pecrPELock != 0 {
		if err := writeReg(ctx, swd, "FLASH_PEKEYR", fPeKeyr, 0x89ABCDEF); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_PEKEYR", fPeKeyr, 0x02030405); err != nil {
			return err
		}
		pecr, err = swd.ReadMem32(ctx, fPecr)
		if err != nil {
			return err
		}
		if pecr&pecrPELock != 0 {
			return errors.New("解锁 STM32L0 FLASH_PECR (PELOCK) 失败")
		}
	}
	if pecr&pecrOptLock != 0 {
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0xFBEAD9C8); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_OPTKEYR", fOptKeyr, 0x24252627); err != nil {
			return err
		}
		pecr, err = swd.ReadMem32(ctx, fPecr)
		if err != nil {
			return err
		}
		if pecr&pecrOptLock != 0 {
			return errors.New("解锁 STM32L0 FLASH_PECR (OPTLOCK) 失败")
		}
	}

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "STM32L0 Option Bytes", fSr, srBSY, srErrs, srErrs|srEOP, srEOP, timeout)
	}
	if err := waitBSY(3 * time.Second); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|srEOP); err != nil {
		return err
	}

	writeOptHalfWord := func(name string, offset uint32, lo16 uint16, timeout time.Duration) error {
		word := uint32(lo16) | (uint32(^lo16) << 16)
		if err := writeReg(ctx, swd, name, obBase+offset, word); err != nil {
			return err
		}
		return waitBSY(timeout)
	}

	// 2. Program WRP complementary words first (never touch 0x1FF80004 USER option word!)
	if patch.WRP != WRPModeKeep {
		wrpr1, wrpr2 := layout.toWRPR(protectMask)
		if err := writeOptHalfWord("STM32L0 OB_WRP01", 0x08, uint16(wrpr1&0xFFFF), 5*time.Second); err != nil {
			return err
		}
		if err := writeOptHalfWord("STM32L0 OB_WRP23", 0x0C, uint16((wrpr1>>16)&0xFFFF), 5*time.Second); err != nil {
			return err
		}
		if layout.hasWRPR2 {
			if err := writeOptHalfWord("STM32L0 OB_WRP45", 0x10, uint16(wrpr2&0xFFFF), 5*time.Second); err != nil {
				return err
			}
		}
	}

	// 3. Program RDP complementary word (0x1FF80000), preserving OPTR[15:8] (e.g. WPRMOD)
	if patch.RDP != RDPModeKeep {
		var rdpByte uint8
		switch patch.RDP {
		case RDPModeLevel0:
			rdpByte = 0xAA
		case RDPModeLevel1:
			rdpByte = 0x00 // OpenOCD OPTION_BYTE_0_PR1 (never 0xCC!)
		}
		lo16 := uint16(optr&0xFF00) | uint16(rdpByte)
		if err := writeOptHalfWord("STM32L0 OB_RDP", 0x00, lo16, 30*time.Second); err != nil {
			return err
		}
	}

	// 4. Trigger OBL_LAUNCH (reloads option bytes & resets target immediately; ignore SWD fault)
	_ = swd.WriteMem32(ctx, fPecr, pecrOBL)
	swd.ClearStickyErrors(ctx)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 9. STM32L5 / STM32U5 (Cortex-M33, stm32l5_ns_flash_regs @ 0x40022000 / 0x50022000)
// ============================================================================

func readProtSTM32U5(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	const (
		nsBase   = 0x40022000
		secBase  = 0x50022000
		offOptr  = 0x40
		offWrp1A = 0x58
		offWrp1B = 0x5C
		offWrp2A = 0x68
		offWrp2B = 0x6C
		optrTZEN = 1 << 31
		wrpUnlk  = 1 << 31
	)
	optr, err := swd.ReadMem32(ctx, nsBase+offOptr)
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_OPTR (0x%08X) 失败: %w", chip.Family, nsBase+offOptr, err)
	}
	tzen := optr&optrTZEN != 0
	rdpByte := uint8(optr & 0xFF)
	rdpLevel := 1
	rdpText := ""
	switch {
	case rdpByte == 0xAA:
		rdpLevel = 0
		rdpText = formatRDPLevel(0)
	case rdpByte == 0xCC:
		rdpLevel = 2
		rdpText = formatRDPLevel(2)
	case tzen && rdpByte == 0x55:
		rdpLevel = 1
		rdpText = "Level 0.5（TrustZone 安全区已锁定 · 非安全区可调试）"
	default:
		rdpLevel = 1
		rdpText = formatRDPLevel(1)
	}

	regBase := uint32(nsBase)
	if tzen && rdpLevel == 0 {
		regBase = secBase
	}
	wrp1a, err := swd.ReadMem32(ctx, regBase+offWrp1A)
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_WRP1AR (0x%08X) 失败: %w", chip.Family, regBase+offWrp1A, err)
	}
	wrp1b, err := swd.ReadMem32(ctx, regBase+offWrp1B)
	if err != nil {
		return nil, fmt.Errorf("读取 %s FLASH_WRP1BR (0x%08X) 失败: %w", chip.Family, regBase+offWrp1B, err)
	}

	geo := g0g4BankGeometry(chip, optr)
	dualBank, pagesPerBank := geo.dualBank, geo.pagesPerBank
	decodeRegion := func(v uint32) (int, int, bool) {
		s := int(v & geo.fieldMask)
		e := int((v >> 16) & geo.fieldMask)
		return s, e, s <= e
	}

	strt1A, end1A, act1A := decodeRegion(wrp1a)
	strt1B, end1B, act1B := decodeRegion(wrp1b)
	regs := map[string]string{
		"FLASH_OPTR":   fmt.Sprintf("0x%08X (RDP=0x%02X, TZEN=%d)", optr, rdpByte, boolToInt(tzen)),
		"FLASH_WRP1AR": fmt.Sprintf("0x%08X (STRT=%d, END=%d)", wrp1a, strt1A, end1A),
		"FLASH_WRP1BR": fmt.Sprintf("0x%08X (STRT=%d, END=%d)", wrp1b, strt1B, end1B),
	}

	var parts []string
	sIdx, eIdx := -1, -1
	wrpActive := false
	wrpLocked := false
	checkLocked := func(v uint32, active bool) {
		if geo.hasWRPLock && active && (v&wrpUnlk) == 0 {
			wrpLocked = true
		}
	}
	addRange := func(label string, s, e, globalOff int) {
		wrpActive = true
		if sIdx < 0 {
			sIdx, eIdx = s+globalOff, e+globalOff
		}
		parts = append(parts, fmt.Sprintf("%s (页 %d–%d)", label, s+globalOff, e+globalOff))
	}
	if act1A {
		addRange("Bank1 区域A", strt1A, end1A, 0)
		checkLocked(wrp1a, true)
	}
	if act1B {
		addRange("Bank1 区域B", strt1B, end1B, 0)
		checkLocked(wrp1b, true)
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
		}{{"FLASH_WRP2AR", "C", regBase + offWrp2A}, {"FLASH_WRP2BR", "D", regBase + offWrp2B}} {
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
				checkLocked(v, true)
			}
		}
	}

	wrpText := "未开启写保护"
	if len(parts) > 0 {
		wrpText = "页写保护已开启：" + strings.Join(parts, " + ")
	}
	var notes []string
	if tzen {
		notes = append(notes, "TrustZone (TZEN=1) 已启用；本工具将保持 TZEN 状态不变。")
	}
	if wrpLocked {
		notes = append(notes, "检测到写保护区已置位硬件锁 (UNLOCK=0)，无法直接解除该区写保护。")
	}

	ctrlName := fmt.Sprintf("%s FLASH_OPTR / WRP1-2 (0x%08X)", chip.Family, regBase+offOptr)
	return &ProtectionStatus{
		Supported:      true,
		Controller:     ctrlName,
		WRPStyle:       "range",
		MaxSectorIndex: maxPages,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        rdpText,
		WRPActive:      wrpActive,
		StartSector:    sIdx,
		EndSector:      eIdx,
		WRPText:        wrpText,
		Notice:         strings.Join(notes, " "),
		Registers:      regs,
	}, nil
}

func applyProtSTM32U5(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	const (
		nsBase     = 0x40022000
		secBase    = 0x50022000
		offNSKeyr  = 0x08
		offOptKeyr = 0x10
		offNSSR    = 0x20
		offNSCR    = 0x28
		offOptr    = 0x40
		offWrp1A   = 0x58
		offWrp1B   = 0x5C
		offWrp2A   = 0x68
		offWrp2B   = 0x6C
		srEOP      = 1 << 0
		srBSY      = 1 << 16
		srErrs     = 0x000020FA // OPERR|PROGERR|WRPERR|PGAERR|SIZERR|PGSERR|OPTWERR
		crOptStrt  = 1 << 17
		crOBL      = 1 << 27
		crOptLock  = 1 << 30
		crLock     = 1 << 31
		optrTZEN   = 1 << 31
		wrpUnlk    = 1 << 31
	)
	cur, err := readProtSTM32U5(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel == 2 {
		return errors.New("目标芯片处于 RDP Level 2 永久锁定状态")
	}
	optr, err := swd.ReadMem32(ctx, nsBase+offOptr)
	if err != nil {
		return err
	}
	tzen := optr&optrTZEN != 0
	rdpByte := uint8(optr & 0xFF)
	if tzen && rdpByte == 0x55 && patch.WRP != WRPModeKeep && patch.RDP != RDPModeLevel0 {
		return errors.New("芯片当前处于 TrustZone RDP Level 0.5，非安全调试口无法直接修改写保护，请先将读保护降级至 Level 0")
	}

	regBase := uint32(nsBase)
	if tzen && rdpByte == 0xAA {
		regBase = secBase
	}
	fKeyr := regBase + offNSKeyr
	fOptKeyr := regBase + offOptKeyr
	fSr := regBase + offNSSR
	fCr := regBase + offNSCR
	fOptr := regBase + offOptr
	fWrp1ar := regBase + offWrp1A
	fWrp1br := regBase + offWrp1B
	fWrp2ar := regBase + offWrp2A
	fWrp2br := regBase + offWrp2B

	geo := g0g4BankGeometry(chip, optr)
	useWrp2 := geo.dualBank || geo.allWRP

	// On STM32U5, check if any active WRP area has UNLOCK=0 (permanently hardware-locked) before modifying WRP.
	writeWRP := patch.WRP != WRPModeKeep
	if writeWRP && geo.hasWRPLock {
		checkAddrs := []uint32{fWrp1ar, fWrp1br}
		if useWrp2 {
			checkAddrs = append(checkAddrs, fWrp2ar, fWrp2br)
		}
		for _, a := range checkAddrs {
			v, rerr := swd.ReadMem32(ctx, a)
			if rerr != nil {
				return rerr
			}
			s := v & geo.fieldMask
			e := (v >> 16) & geo.fieldMask
			if s <= e && (v&wrpUnlk) == 0 {
				return fmt.Errorf("STM32U5 写保护寄存器 0x%08X 已置位硬件锁 (UNLOCK=0)，无法直接修改写保护区间", a)
			}
		}
	}

	switch patch.RDP {
	case RDPModeLevel0:
		optr = (optr & ^uint32(0xFF)) | 0xAA
	case RDPModeLevel1:
		// Always use 0xBB (never 0x55 which means Level 0.5 when TZEN=1, and never 0xCC!)
		optr = (optr & ^uint32(0xFF)) | 0xBB
	}

	var wrp1a, wrp1b, wrp2a, wrp2b uint32
	if writeWRP {
		wrp1a, wrp1b, wrp2a, wrp2b, err = computeRangeWRPRegs(chip.Family, geo, cur.MaxSectorIndex, patch)
		if err != nil {
			return err
		}
	}

	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return err
	}
	if (cr & crLock) != 0 {
		if err := writeReg(ctx, swd, "FLASH_NSKEYR", fKeyr, 0x45670123); err != nil {
			return err
		}
		if err := writeReg(ctx, swd, "FLASH_NSKEYR", fKeyr, 0xCDEF89AB); err != nil {
			return err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return err
		}
		if (cr & crLock) != 0 {
			return errors.New("解锁 FLASH_NSCR (NSLOCK) 失败")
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
			return errors.New("解锁 FLASH_NSCR (OPTLOCK) 失败")
		}
	}

	waitBSY := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, chip.Family+" Option Bytes", fSr, srBSY, srErrs, srErrs|srEOP, srEOP, timeout)
	}
	if err := waitBSY(3 * time.Second); err != nil {
		return err
	}
	if err := writeReg(ctx, swd, "FLASH_NSSR", fSr, srErrs|srEOP); err != nil {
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

	if err := writeReg(ctx, swd, "FLASH_NSCR(OPTSTRT)", fCr, crOptStrt); err != nil {
		return err
	}
	if err := waitBSY(35 * time.Second); err != nil {
		return err
	}

	_ = swd.WriteMem32(ctx, fCr, crOBL)
	swd.ClearStickyErrors(ctx)
	_ = swd.ResetAndRun(ctx)
	return nil
}

// ============================================================================
// 10. WHXY CW32L010 / CW32L011 / CW32L012 / CW32F030
//     (FLASH_CR1.SECURITY + FLASH_PAGELOCK @ 0x40022000 + ISP RDP trigger)
// ============================================================================

func enableCW32FlashClock(ctx context.Context, swd *dap.Client, layout cw32Layout) error {
	ahben, err := swd.ReadMem32(ctx, layout.sysAhbEn)
	if err != nil {
		return fmt.Errorf("读取 CW32 SYSCTRL->AHBEN (0x%08X) 失败: %w", layout.sysAhbEn, err)
	}
	const flashClkBit = 1 << 1
	if ahben&flashClkBit != 0 {
		return nil
	}
	val := ahben | flashClkBit
	if layout.ahbEnKey != 0 {
		val = layout.ahbEnKey | (ahben & 0xFFFF) | flashClkBit
	}
	return writeReg(ctx, swd, "CW32 SYSCTRL->AHBEN", layout.sysAhbEn, val)
}

func formatCW32RDPLevel(level int) string {
	switch level {
	case 0:
		return formatRDPLevel(0)
	case 1:
		return formatRDPLevel(1)
	case 2:
		return "Level 2（SWD 调试口已禁用 · 仅可通过串口 ISP 降级解锁）"
	case 3:
		return "Level 3（永久锁定 · SWD 与 ISP 均已永久禁用）"
	default:
		return fmt.Sprintf("Level %d", level)
	}
}

func readProtCW32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo) (*ProtectionStatus, error) {
	layout := cw32OptionLayout(chip)
	if !layout.supported {
		return &ProtectionStatus{
			Supported:  false,
			Controller: fmt.Sprintf("%s（未核验的 CW32 子系列，请使用官方烧录工具或专用算法）", chip.Name),
			WRPStyle:   "flm",
			RDPText:    "暂未内置该 CW32 子系列寄存器映射",
			WRPText:    "暂未内置该 CW32 子系列寄存器映射",
		}, nil
	}
	if err := enableCW32FlashClock(ctx, swd, layout); err != nil {
		return nil, err
	}
	cr1, err := swd.ReadMem32(ctx, layout.flashBase+0x00)
	if err != nil {
		return nil, fmt.Errorf("读取 CW32 FLASH_CR1 (0x%08X) 失败: %w", layout.flashBase, err)
	}
	pagelock, err := swd.ReadMem32(ctx, layout.flashBase+0x08)
	if err != nil {
		return nil, fmt.Errorf("读取 CW32 FLASH_PAGELOCK (0x%08X) 失败: %w", layout.flashBase+0x08, err)
	}

	rdpLevel := int((cr1 >> layout.secPos) & 0x03)
	validMask := lowBits(layout.groups)
	// On CW32, PAGELOCK bit=1 means UNLOCKED, bit=0 means LOCKED.
	protectMask := (^pagelock) & validMask

	wrpText := "运行期 PAGELOCK 已全部解锁 (0x00000000)"
	if protectMask == validMask {
		wrpText = fmt.Sprintf("运行期 PAGELOCK 全片写保护 (掩码 0x%08X · 复位默认锁定，烧录算法会自动临时解锁)", protectMask)
	} else if protectMask != 0 {
		wrpText = "运行期 PAGELOCK " + formatMaskWRP(protectMask, validMask)
	}

	return &ProtectionStatus{
		Supported:      true,
		Controller:     fmt.Sprintf("WHXY %s FLASH_CR1.SECURITY / PAGELOCK (0x%08X)", layout.familyLabel, layout.flashBase),
		WRPStyle:       "mask",
		MaxSectorIndex: layout.groups - 1,
		RDPLevel:       rdpLevel,
		RDPActive:      rdpLevel > 0,
		RDPText:        formatCW32RDPLevel(rdpLevel),
		WRPActive:      protectMask != 0,
		ProtectMask:    protectMask,
		StartSector:    -1,
		EndSector:      -1,
		WRPText:        wrpText,
		Notice:         "CW32 读保护修改存在硬件次数限制（约 48 次），请勿频繁切换；PAGELOCK 为易失性运行期页锁（复位后恢复全锁定，不影响 FLM 正常烧录）。",
		Registers: map[string]string{
			"FLASH_CR1":      fmt.Sprintf("0x%08X (SECURITY=%d)", cr1, rdpLevel),
			"FLASH_PAGELOCK": fmt.Sprintf("0x%08X", pagelock&0xFFFF),
		},
	}, nil
}

func applyProtCW32(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, patch ProtectionPatch) error {
	layout := cw32OptionLayout(chip)
	if !layout.supported {
		return fmt.Errorf("芯片 %s 暂未内置已核验的 CW32 选项字节寄存器映射，已安全拒绝写入", chip.Name)
	}
	cur, err := readProtCW32(ctx, swd, chip)
	if err != nil {
		return err
	}
	if cur.RDPLevel >= 2 {
		return fmt.Errorf("目标 %s 芯片处于 Level %d 保护状态（SWD 已禁用），无法通过 SWD 修改", layout.familyLabel, cur.RDPLevel)
	}

	validMask := lowBits(layout.groups)
	targetProtectMask := cur.ProtectMask
	if patch.WRP != WRPModeKeep {
		switch patch.WRP {
		case WRPModeNone:
			targetProtectMask = 0
		case WRPModeAll:
			targetProtectMask = validMask
		case WRPModeMask:
			if err := validateProtectMask(patch.ProtectMask, validMask, cur.MaxSectorIndex); err != nil {
				return err
			}
			targetProtectMask = patch.ProtectMask & validMask
		case WRPModeRange:
			var rerr error
			targetProtectMask, rerr = rangeToBitMask(patch.StartSector, patch.EndSector, cur.MaxSectorIndex)
			if rerr != nil {
				return rerr
			}
		}
	}

	// 1. Apply Readout Protection (Level 0 or Level 1 ONLY — Level 2/3 are strictly blocked!)
	if patch.RDP != RDPModeKeep {
		var targetLevel uint32
		switch patch.RDP {
		case RDPModeLevel0:
			targetLevel = 0
		case RDPModeLevel1:
			targetLevel = 1
		default:
			return errors.New("安全拦截：CW32 仅允许通过 SWD 设置读保护 Level 0 或 Level 1（禁止 Level 2 / Level 3）")
		}
		// Match official WHXY SDK: skip triggering ISP reset when already at the requested level to preserve ~48-cycle RDP endurance!
		if uint32(cur.RDPLevel) != targetLevel {
			if err := writeReg(ctx, swd, "CW32 ISP_RDP", layout.ispRdpAddr, 0x5A50|(targetLevel&0x03)); err != nil {
				return err
			}
			// Writing 0x5A5AABCD triggers an immediate MCU reset & hardware RDP update (plus mass erase on Level 1 -> Level 0).
			_ = swd.WriteMem32(ctx, layout.ispTrigAddr, 0x5A5AABCD)
			swd.ClearStickyErrors(ctx)

			// Wait for the chip to finish RDP update / mass erase and accept SWD again.
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				if err := ctx.Err(); err != nil {
					return err
				}
				_, _ = swd.ConnectSWD(ctx, 1_000_000)
				_ = swd.Halt(ctx)
				if err := enableCW32FlashClock(ctx, swd, layout); err == nil {
					if cr1, rerr := swd.ReadMem32(ctx, layout.flashBase); rerr == nil {
						if ((cr1 >> layout.secPos) & 0x03) == targetLevel {
							break
						}
					}
				}
				time.Sleep(40 * time.Millisecond)
			}
		}
	}

	// 2. Apply volatile runtime PAGELOCK (bit=1 -> UNLOCKED, bit=0 -> LOCKED; upper 16 bits = KEY 0x5A5A)
	if patch.WRP != WRPModeKeep {
		if err := enableCW32FlashClock(ctx, swd, layout); err != nil {
			return err
		}
		unlockMask := (^targetProtectMask) & validMask
		if err := writeReg(ctx, swd, "CW32 FLASH_PAGELOCK", layout.flashBase+0x08, 0x5A5A0000|unlockMask); err != nil {
			return err
		}
	}
	return nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
