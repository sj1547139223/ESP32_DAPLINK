package flasher

import (
	"context"
	"strings"
	"testing"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

func TestExtendedProtectionGeometry(t *testing.T) {
	// STM32C0, WL, WB, L5, U5 range geometries
	cases := []struct {
		name           string
		chip           dap.TargetChipInfo
		optr           uint32
		dual           bool
		pageKB, pages  uint32
		mask           uint32
		allWRP, wrpLck bool
	}{
		{"C031", dap.TargetChipInfo{Family: "STM32C0", DevID: 0x453, FlashSizeKB: 32, OBKind: dap.OBKindSTM32G0}, 0, false, 2, 16, 0x0F, false, false},
		{"C051", dap.TargetChipInfo{Family: "STM32C0", DevID: 0x44C, FlashSizeKB: 64, OBKind: dap.OBKindSTM32G0}, 0, false, 2, 32, 0x1F, false, false},
		{"C071", dap.TargetChipInfo{Family: "STM32C0", DevID: 0x493, FlashSizeKB: 128, OBKind: dap.OBKindSTM32G0}, 0, false, 2, 64, 0x3F, false, false},
		{"C091_noDevID", dap.TargetChipInfo{Family: "STM32C0", DevID: 0, FlashSizeKB: 256, OBKind: dap.OBKindSTM32G0}, 1 << 21, false, 2, 128, 0x7F, false, false},
		{"WLE5", dap.TargetChipInfo{Family: "STM32WL", DevID: 0x497, FlashSizeKB: 256, OBKind: dap.OBKindSTM32WL}, 0, false, 2, 128, 0x7F, false, false},
		{"WB55", dap.TargetChipInfo{Family: "STM32WB", DevID: 0x495, FlashSizeKB: 1024, OBKind: dap.OBKindSTM32WL}, 0, false, 4, 256, 0xFF, false, false},
		{"WB35", dap.TargetChipInfo{Family: "STM32WB", DevID: 0x496, FlashSizeKB: 512, OBKind: dap.OBKindSTM32WL}, 0, false, 4, 128, 0x7F, false, false},
		{"WB15_nonPow2", dap.TargetChipInfo{Family: "STM32WB", DevID: 0x494, FlashSizeKB: 320, OBKind: dap.OBKindSTM32WL}, 0, false, 2, 160, 0xFF, false, false},
		{"L552_dual", dap.TargetChipInfo{Family: "STM32L5", DevID: 0x472, FlashSizeKB: 512, OBKind: dap.OBKindSTM32U5}, 1 << 22, true, 2, 128, 0x7F, false, false},
		{"L552_single", dap.TargetChipInfo{Family: "STM32L5", DevID: 0x472, FlashSizeKB: 512, OBKind: dap.OBKindSTM32U5}, 0, false, 4, 128, 0x7F, true, false},
		{"U535_dual", dap.TargetChipInfo{Family: "STM32U5", DevID: 0x455, FlashSizeKB: 512, OBKind: dap.OBKindSTM32U5}, 0, true, 8, 32, 0x1F, false, true},
		{"U575_dual", dap.TargetChipInfo{Family: "STM32U5", DevID: 0x482, FlashSizeKB: 2048, OBKind: dap.OBKindSTM32U5}, 0, true, 8, 128, 0x7F, false, true},
		{"U595_dual", dap.TargetChipInfo{Family: "STM32U5", DevID: 0x481, FlashSizeKB: 4096, OBKind: dap.OBKindSTM32U5}, 0, true, 8, 256, 0xFF, false, true},
	}
	for _, tc := range cases {
		g := g0g4BankGeometry(tc.chip, tc.optr)
		if g.dualBank != tc.dual || g.pageKB != tc.pageKB || g.pagesPerBank != tc.pages || g.fieldMask != tc.mask || g.allWRP != tc.allWRP || g.hasWRPLock != tc.wrpLck {
			t.Errorf("%s: got %+v, want dual=%v pageKB=%d pages=%d mask=0x%X allWRP=%v wrpLck=%v",
				tc.name, g, tc.dual, tc.pageKB, tc.pages, tc.mask, tc.allWRP, tc.wrpLck)
		}
	}

	// STM32L0 Cat.3 (64KB) & Cat.5 (192KB with WRPR2)
	l064 := stm32L0Layout(dap.TargetChipInfo{DevID: 0x417, FlashSizeKB: 64})
	if l064.hasWRPR2 || l064.groups != 16 || l064.validMask() != 0xFFFF {
		t.Fatalf("L0 64KB layout: %+v", l064)
	}
	l0192 := stm32L0Layout(dap.TargetChipInfo{DevID: 0x447, FlashSizeKB: 192})
	if !l0192.hasWRPR2 || l0192.groups != 24 || l0192.sectorsPerBit != 2 {
		t.Fatalf("L0 192KB layout: %+v", l0192)
	}
	w1, w2 := l0192.toWRPR((1 << 0) | (1 << 16) | (1 << 23))
	if w1 != 0x00000003 || w2 != 0x0000C003 {
		t.Fatalf("L0 192KB toWRPR: w1=0x%08X w2=0x%08X", w1, w2)
	}
	if back := l0192.protectedMask(w1, w2); back != ((1<<0)|(1<<16)|(1<<23)) {
		t.Fatalf("L0 192KB round-trip mask=0x%08X", back)
	}

	// CW32 verified vs unverified variants
	l012 := cw32OptionLayout(dap.TargetChipInfo{Family: "CW32L0", Name: "CW32L012", FlashSizeKB: 64})
	if !l012.supported || l012.secPos != 5 || l012.sysAhbEn != 0x40004030 || l012.ispRdpAddr != 0x4000431C || l012.groups != 16 {
		t.Fatalf("CW32L012 layout: %+v", l012)
	}
	l012_32 := cw32OptionLayout(dap.TargetChipInfo{Family: "CW32L0", Name: "CW32L012", FlashSizeKB: 32})
	if !l012_32.supported || l012_32.groups != 8 {
		t.Fatalf("CW32L012 32KB layout: %+v", l012_32)
	}
	f030 := cw32OptionLayout(dap.TargetChipInfo{Family: "CW32F0", Name: "CW32F030", FlashSizeKB: 64})
	if !f030.supported || f030.secPos != 6 || f030.sysAhbEn != 0x40010030 || f030.ahbEnKey != 0 || f030.ispRdpAddr != 0x4001031C {
		t.Fatalf("CW32F030 layout: %+v", f030)
	}
	l083 := cw32OptionLayout(dap.TargetChipInfo{Family: "CW32L0", Name: "CW32L083", FlashSizeKB: 256})
	if l083.supported {
		t.Fatalf("unverified CW32L083 must not be marked supported: %+v", l083)
	}
}

func TestCW32L012ProtectionDriverAndFlashCoexistence(t *testing.T) {
	var (
		ahbEn    uint32
		cr1      uint32
		pageLock uint32 // hardware reset default = 0x0000 (all locked)
		ispRdp   uint32
		ispTrigs int
	)

	sim := newSimSTM32G0()
	sim.put32(0x40015800, 0) // not STM32
	sim.put32(0x001007E0, 0x32335743)
	sim.put32(0x001007E4, 0x3231304C)
	sim.put32(0x40004304, 1<<6)

	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x40004030:
			return ahbEn, true
		case 0x40022000:
			if ahbEn&(1<<1) == 0 {
				return 0, true // clock gated
			}
			return cr1, true
		case 0x40022008:
			if ahbEn&(1<<1) == 0 {
				return 0, true
			}
			return pageLock, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x40004030:
			if (val >> 16) == 0x5A5A {
				ahbEn = val & 0xFFFF
			}
			return true
		case 0x40022008:
			if ahbEn&(1<<1) != 0 && (val>>16) == 0x5A5A {
				pageLock = val & 0xFFFF
			}
			return true
		case 0x4000431C:
			ispRdp = val
			return true
		case 0x40004370:
			if val == 0x5A5AABCD && (ispRdp&0xFFF0) == 0x5A50 {
				ispTrigs++
				lvl := ispRdp & 0x03
				cr1 = (cr1 &^ (0x03 << 5)) | (lvl << 5)
				// Hardware MCU reset clears AHBEN and re-locks PAGELOCK to 0x0000!
				ahbEn = 0
				pageLock = 0
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Vendor: "WHXY", Family: "CW32L0", Name: "CW32L012", FlashBase: 0x00000000, FlashSizeKB: 64, OBKind: dap.OBKindCW32}

	// 1. Read default reset state (Level 0, PAGELOCK=0x0000 -> ProtectMask=0xFFFF)
	st, err := ReadProtection(ctx, swd, chip)
	if err != nil {
		t.Fatalf("ReadProtection CW32L012: %v", err)
	}
	if !st.Supported || st.RDPLevel != 0 || st.RDPActive || !st.WRPActive || st.ProtectMask != 0xFFFF {
		t.Fatalf("unexpected initial CW32L012 status: %+v", st)
	}

	// 2. Apply partial PAGELOCK (range 0-3) without triggering ISP reset!
	st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeRange, StartSector: 0, EndSector: 3}, nil)
	if err != nil {
		t.Fatalf("ApplyProtection PAGELOCK range: %v", err)
	}
	if ispTrigs != 0 || pageLock != 0xFFF0 || st.ProtectMask != 0x000F || st.Mismatch != "" {
		t.Fatalf("CW32 PAGELOCK mismatch: ispTrigs=%d pageLock=0x%04X st=%+v", ispTrigs, pageLock, st)
	}

	// 3. Apply RDP Level 1 -> triggers ISP reset with 0x5A51
	st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil)
	if err != nil {
		t.Fatalf("ApplyProtection RDP Level 1: %v", err)
	}
	if ispTrigs != 1 || st.RDPLevel != 1 || !st.RDPActive || st.Mismatch != "" {
		t.Fatalf("CW32 RDP Level 1 mismatch: ispTrigs=%d st=%+v", ispTrigs, st)
	}

	// 4. Re-applying RDP Level 1 when already Level 1 must NOT waste an ISP RDP cycle!
	st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil)
	if err != nil || ispTrigs != 1 {
		t.Fatalf("expected no duplicate ISP trigger when already Level 1: ispTrigs=%d err=%v", ispTrigs, err)
	}

	// 5. Downgrade RDP Level 1 -> Level 0 + WRP=none: unlocks RDP AND clears PAGELOCK after reset!
	st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeNone}, nil)
	if err != nil {
		t.Fatalf("ApplyProtection RDP Level 0 + WRP none: %v", err)
	}
	if ispTrigs != 2 || st.RDPLevel != 0 || st.RDPActive || st.WRPActive || pageLock != 0xFFFF || st.Mismatch != "" {
		t.Fatalf("CW32 unlock failed: ispTrigs=%d pageLock=0x%04X st=%+v", ispTrigs, pageLock, st)
	}

	// 6. Safety: Level 2 / Level 3 read-back must block SWD ApplyProtection; ParseProtectionStrings must reject level3!
	if _, err := ParseProtectionStrings("level3", "keep"); err == nil {
		t.Fatalf("expected ParseProtectionStrings to reject level3")
	}
	cr1 = 2 << 5
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil); err == nil {
		t.Fatalf("expected ApplyProtection to refuse CW32 SECURITY=2")
	}

	// 7. ExecuteFlash with AutoUnlockBefore=false must NOT block when CW32 is Level 0 with reset-default PAGELOCK=0x0000!
	cr1 = 0
	pageLock = 0
	flm := &flashalgo.ParsedFLM{
		Code:              make([]byte, 0x140),
		CodeSize:          0x140,
		StaticBaseOffset:  0x100,
		StackSize:         512,
		InitOffset:        0x000,
		HasInit:           true,
		UnInitOffset:      0x004,
		HasUnInit:         true,
		EraseSectorOffset: 0x00C,
		HasEraseSector:    true,
		ProgramPageOffset: 0x010,
		HasProgramPage:    true,
		Device: flashalgo.FlashDeviceInfo{
			Name:     "FlashCW32L012",
			DevAddr:  0x00000000,
			DevSize:  64 * 1024,
			PageSize: 512,
			ValEmpty: 0xFF,
			Sectors:  []flashalgo.FlashSector{{Size: 512, Address: 0}},
		},
	}
	img, _ := flashalgo.ParseFirmwareBytes("cw.bin", []byte{0x11, 0x22, 0x33, 0x44}, 0x00000000)
	if _, err := ExecuteFlash(ctx, swd, FlashOptions{Image: img, FLM: flm, EraseMode: EraseSector, AutoUnlockBefore: false, Verify: false}); err != nil {
		t.Fatalf("ExecuteFlash on unlocked CW32 with default PAGELOCK=0x0000 failed: %v", err)
	}
}

func TestCW32F030ProtectionDriverAndGuard(t *testing.T) {
	var (
		ahbEn    uint32
		cr1      uint32
		pageLock uint32 = 0xFFFF
		ispRdp   uint32
		ispTrigs int
	)
	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x40010030:
			return ahbEn, true
		case 0x40022000:
			if ahbEn&(1<<1) == 0 {
				return 0, true
			}
			return cr1, true
		case 0x40022008:
			if ahbEn&(1<<1) == 0 {
				return 0, true
			}
			return pageLock, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x40010030:
			// CW32F030 AHBEN has NO 0x5A5A key!
			if (val >> 16) == 0 {
				ahbEn = val
			}
			return true
		case 0x40022008:
			if ahbEn&(1<<1) != 0 && (val>>16) == 0x5A5A {
				pageLock = val & 0xFFFF
			}
			return true
		case 0x4001031C:
			ispRdp = val
			return true
		case 0x40010370:
			if val == 0x5A5AABCD && (ispRdp&0xFFF0) == 0x5A50 {
				ispTrigs++
				// CW32F030 SECURITY lives at bits [7:6]!
				cr1 = (cr1 &^ (0x03 << 6)) | ((ispRdp & 0x03) << 6)
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	f030 := dap.TargetChipInfo{Vendor: "WHXY", Family: "CW32F0", Name: "CW32F030", FlashBase: 0x00000000, FlashSizeKB: 64, OBKind: dap.OBKindCW32}
	st, err := ApplyProtection(ctx, swd, f030, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeMask, ProtectMask: 0x0005}, nil)
	if err != nil {
		t.Fatalf("CW32F030 apply: %v", err)
	}
	if ispTrigs != 1 || st.RDPLevel != 1 || st.ProtectMask != 0x0005 || st.Mismatch != "" {
		t.Fatalf("CW32F030 unexpected result: ispTrigs=%d cr1=0x%X st=%+v", ispTrigs, cr1, st)
	}

	// Unverified CW32L083 must be safely refused without touching ISP registers!
	l083 := dap.TargetChipInfo{Vendor: "WHXY", Family: "CW32L0", Name: "CW32L083", FlashSizeKB: 256, OBKind: dap.OBKindCW32}
	if stU, err := ReadProtection(ctx, swd, l083); err != nil || stU.Supported {
		t.Fatalf("CW32L083 ReadProtection should report Supported=false: st=%+v err=%v", stU, err)
	}
	if _, err := ApplyProtection(ctx, swd, l083, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil); err == nil {
		t.Fatalf("CW32L083 ApplyProtection should refuse unverified layout")
	}
}

func TestSTM32L0ProtectionDriver(t *testing.T) {
	var (
		pecr     uint32 = (1 << 0) | (1 << 1) | (1 << 2) // PELOCK | PRGLOCK | OPTLOCK
		optr     uint32 = 0x007000AA                     // RDP=0xAA, WPRMOD=0, USER=0x70
		wrpr1    uint32 = 0x00000000
		wrpr2    uint32 = 0x00000000
		peSeq    int
		optSeq   int
		oblFired bool
	)

	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x40022004:
			return pecr, true
		case 0x40022018:
			return 0, true // SR: not busy, no errors
		case 0x4002201C:
			return optr, true
		case 0x40022020:
			return wrpr1, true
		case 0x40022080:
			return wrpr2, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x4002200C: // PEKEYR
			if val == 0x89ABCDEF {
				peSeq = 1
			} else if val == 0x02030405 && peSeq == 1 {
				pecr &^= 1 << 0
			}
			return true
		case 0x40022014: // OPTKEYR
			if val == 0xFBEAD9C8 && pecr&(1<<0) == 0 {
				optSeq = 1
			} else if val == 0x24252627 && optSeq == 1 {
				pecr &^= 1 << 2
			}
			return true
		case 0x40022004: // PECR
			if val&(1<<18) != 0 && pecr&(1<<2) == 0 {
				oblFired = true
				pecr = (1 << 0) | (1 << 1) | (1 << 2)
			}
			return true
		case 0x40022018: // SR clear
			return true
		case 0x1FF80000, 0x1FF80008, 0x1FF8000C, 0x1FF80010:
			if pecr&(1<<2) != 0 {
				return true
			}
			lo := uint16(val & 0xFFFF)
			hi := uint16(val >> 16)
			if hi != ^lo {
				t.Errorf("STM32L0 OB write at 0x%08X is not complementary: 0x%08X", addr, val)
				return true
			}
			switch addr {
			case 0x1FF80000:
				optr = (optr & 0xFFFF0000) | uint32(lo)
			case 0x1FF80008:
				wrpr1 = (wrpr1 & 0xFFFF0000) | uint32(lo)
			case 0x1FF8000C:
				wrpr1 = (wrpr1 & 0x0000FFFF) | (uint32(lo) << 16)
			case 0x1FF80010:
				wrpr2 = uint32(lo)
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "STM32L0", Name: "STM32L071RZ", DevID: 0x447, FlashSizeKB: 192, OBKind: dap.OBKindSTM32L0}

	st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeRange, StartSector: 15, EndSector: 17}, nil)
	if err != nil {
		t.Fatalf("STM32L0 apply: %v", err)
	}
	if !oblFired || st.RDPLevel != 1 || !st.WRPActive || st.ProtectMask != 0x00038000 || st.Mismatch != "" {
		t.Fatalf("STM32L0 unexpected state: obl=%v wrpr1=0x%08X wrpr2=0x%08X st=%+v", oblFired, wrpr1, wrpr2, st)
	}
	if wrpr1 != 0xC0000000 || wrpr2 != 0x0000000F {
		t.Fatalf("STM32L0 192KB WRPR/WRPR2 mismatch: wrpr1=0x%08X wrpr2=0x%08X", wrpr1, wrpr2)
	}
	if len(sim.memWrites[0x1FF80004]) != 0 {
		t.Fatalf("STM32L0 USER option byte 0x1FF80004 must never be written!")
	}

	// WPRMOD=1 (PCROP) must block WRP modification!
	optr |= 1 << 8
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeNone}, nil); err == nil {
		t.Fatalf("expected STM32L0 WPRMOD=1 to block WRP change")
	}
}

func TestSTM32WLAndWBProtectionDriver(t *testing.T) {
	var (
		sr       uint32
		cr       uint32 = (1 << 31) | (1 << 30)
		optr     uint32 = 0xFFFFFEAA
		wrp1a    uint32 = 0x0000007F
		wrp1b    uint32 = 0x0000007F
		kSeq     int
		oSeq     int
		oblFired bool
	)
	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x58004010:
			return sr, true
		case 0x58004014:
			return cr, true
		case 0x58004020:
			return optr, true
		case 0x5800402C:
			return wrp1a, true
		case 0x58004030:
			return wrp1b, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x58004008:
			if val == 0x45670123 {
				kSeq = 1
			} else if val == 0xCDEF89AB && kSeq == 1 {
				cr &^= 1 << 31
			}
			return true
		case 0x5800400C:
			if val == 0x08192A3B && cr&(1<<31) == 0 {
				oSeq = 1
			} else if val == 0x4C5D6E7F && oSeq == 1 {
				cr &^= 1 << 30
			}
			return true
		case 0x58004010:
			return true
		case 0x58004014:
			if val&(1<<27) != 0 {
				oblFired = true
				cr = (1 << 31) | (1 << 30)
			}
			return true
		case 0x58004020:
			if cr&(1<<30) == 0 {
				optr = val
			}
			return true
		case 0x5800402C:
			if cr&(1<<30) == 0 {
				wrp1a = val
			}
			return true
		case 0x58004030:
			if cr&(1<<30) == 0 {
				wrp1b = val
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	wl := dap.TargetChipInfo{Family: "STM32WL", Name: "STM32WLE5JC", DevID: 0x497, FlashSizeKB: 256, OBKind: dap.OBKindSTM32WL}
	st, err := ApplyProtection(ctx, swd, wl, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeRange, StartSector: 0, EndSector: 7}, nil)
	if err != nil {
		t.Fatalf("STM32WL apply: %v", err)
	}
	if !oblFired || st.RDPLevel != 1 || !st.WRPActive || st.StartSector != 0 || st.EndSector != 7 || st.Mismatch != "" {
		t.Fatalf("STM32WL state mismatch: obl=%v optr=0x%08X wrp1a=0x%08X st=%+v", oblFired, optr, wrp1a, st)
	}

	// PESD=1 (CPU2 RF stack suspend) must refuse option byte writes cleanly!
	sr = 1 << 19
	if _, err := ApplyProtection(ctx, swd, wl, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeNone}, nil); err == nil || !strings.Contains(err.Error(), "PESD") {
		t.Fatalf("expected PESD safety rejection, got: %v", err)
	}
}

func TestSTM32L5AndU5ProtectionDriver(t *testing.T) {
	// 1. STM32U575 (TZEN=0): verify UNLOCK bit 31 is ALWAYS preserved, RDP=0xBB (never 0x55), and UNLOCK=0 blocks WRP edit.
	var (
		base   uint32 = 0x40022000
		nscr   uint32 = (1 << 31) | (1 << 30)
		optr   uint32 = 0x000000AA // TZEN=0, RDP=0xAA
		wrp1a  uint32 = (1 << 31) | 0x7F
		wrp1b  uint32 = (1 << 31) | 0x7F
		wrp2a  uint32 = (1 << 31) | 0x7F
		wrp2b  uint32 = (1 << 31) | 0x7F
		kSeq   int
		oSeq   int
		oblCnt int
	)

	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		// OPTR is always read at NS 0x40022040 first
		if addr == 0x40022040 || addr == base+0x40 {
			return optr, true
		}
		switch addr {
		case base + 0x20:
			return 0, true
		case base + 0x28:
			return nscr, true
		case base + 0x58:
			return wrp1a, true
		case base + 0x5C:
			return wrp1b, true
		case base + 0x68:
			return wrp2a, true
		case base + 0x6C:
			return wrp2b, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case base + 0x08:
			if val == 0x45670123 {
				kSeq = 1
			} else if val == 0xCDEF89AB && kSeq == 1 {
				nscr &^= 1 << 31
			}
			return true
		case base + 0x10:
			if val == 0x08192A3B && nscr&(1<<31) == 0 {
				oSeq = 1
			} else if val == 0x4C5D6E7F && oSeq == 1 {
				nscr &^= 1 << 30
			}
			return true
		case base + 0x20:
			return true
		case base + 0x28:
			if val&(1<<27) != 0 {
				oblCnt++
				nscr = (1 << 31) | (1 << 30)
			}
			return true
		case base + 0x40:
			if nscr&(1<<30) == 0 {
				optr = val
			}
			return true
		case base + 0x58:
			if nscr&(1<<30) == 0 {
				wrp1a = val
			}
			return true
		case base + 0x5C:
			if nscr&(1<<30) == 0 {
				wrp1b = val
			}
			return true
		case base + 0x68:
			if nscr&(1<<30) == 0 {
				wrp2a = val
			}
			return true
		case base + 0x6C:
			if nscr&(1<<30) == 0 {
				wrp2b = val
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	u5 := dap.TargetChipInfo{Family: "STM32U5", Name: "STM32U575RI", DevID: 0x482, FlashSizeKB: 2048, OBKind: dap.OBKindSTM32U5}
	st, err := ApplyProtection(ctx, swd, u5, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeRange, StartSector: 2, EndSector: 5}, nil)
	if err != nil {
		t.Fatalf("STM32U5 apply: %v", err)
	}
	if oblCnt != 1 || (optr&0xFF) != 0xBB || st.RDPLevel != 1 || !st.WRPActive || st.StartSector != 2 || st.EndSector != 5 || st.Mismatch != "" {
		t.Fatalf("STM32U5 state mismatch: obl=%d optr=0x%08X wrp1a=0x%08X st=%+v", oblCnt, optr, wrp1a, st)
	}
	for name, v := range map[string]uint32{"WRP1AR": wrp1a, "WRP1BR": wrp1b, "WRP2AR": wrp2a, "WRP2BR": wrp2b} {
		if v&(1<<31) == 0 {
			t.Fatalf("CRITICAL: STM32U5 %s cleared UNLOCK bit 31 (0x%08X)!", name, v)
		}
	}

	// 2. STM32U5 with active WRP area having UNLOCK=0 must refuse WRP modification!
	wrp1a = (5 << 16) | 2 // UNLOCK=0!
	if _, err := ApplyProtection(ctx, swd, u5, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeNone}, nil); err == nil {
		t.Fatalf("expected STM32U5 UNLOCK=0 WRP area to refuse modification")
	}

	// 3. STM32U5 with TrustZone TZEN=1 and RDP=0 must use Secure alias 0x50022000 and preserve TZEN!
	base = 0x50022000
	optr = (1 << 31) | 0xAA
	wrp1a = (1 << 31) | 0x7F
	nscr = (1 << 31) | (1 << 30)
	kSeq, oSeq = 0, 0
	st, err = ApplyProtection(ctx, swd, u5, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeRange, StartSector: 130, EndSector: 135}, nil)
	if err != nil {
		t.Fatalf("STM32U5 TZEN=1 Secure alias apply: %v", err)
	}
	if optr&(1<<31) == 0 || wrp2a != ((1<<31)|(7<<16)|2) || st.StartSector != 130 || st.EndSector != 135 || st.Mismatch != "" {
		t.Fatalf("STM32U5 TZEN=1 Secure alias mismatch: optr=0x%08X wrp2a=0x%08X st=%+v", optr, wrp2a, st)
	}

	// 4. STM32U5 with TrustZone TZEN=1 and RDP=0x55 (Level 0.5) reports Level 0.5 and refuses WRP-only change!
	base = 0x40022000
	optr = (1 << 31) | 0x55
	st05, err := ReadProtection(ctx, swd, u5)
	if err != nil || !strings.Contains(st05.RDPText, "Level 0.5") {
		t.Fatalf("expected Level 0.5 report for TZEN=1 RDP=0x55, got st=%+v err=%v", st05, err)
	}
	if _, err := ApplyProtection(ctx, swd, u5, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeNone}, nil); err == nil {
		t.Fatalf("expected Level 0.5 WRP-only write to be refused")
	}

	// 5. STM32L552 (hasWRPLock=false): verify bit 31 is NOT set in WRP1AR!
	optr = (1 << 22) | 0xAA // DBANK=1, TZEN=0, RDP=0xAA
	wrp1a, wrp1b, wrp2a, wrp2b = 0x7F, 0x7F, 0x7F, 0x7F
	nscr = (1 << 31) | (1 << 30)
	kSeq, oSeq = 0, 0
	l5 := dap.TargetChipInfo{Family: "STM32L5", Name: "STM32L552ZE", DevID: 0x472, FlashSizeKB: 512, OBKind: dap.OBKindSTM32U5}
	stL5, err := ApplyProtection(ctx, swd, l5, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeRange, StartSector: 0, EndSector: 3}, nil)
	if err != nil {
		t.Fatalf("STM32L5 apply: %v", err)
	}
	if wrp1a != (3<<16) || stL5.StartSector != 0 || stL5.EndSector != 3 || stL5.Mismatch != "" {
		t.Fatalf("STM32L5 WRP1AR mismatch: wrp1a=0x%08X st=%+v", wrp1a, stL5)
	}
}

func TestSTM32C0ProtectionAndDirectFlash(t *testing.T) {
	sim := newSimSTM32G0()
	sim.put32(0x40015800, 0x10000453) // STM32C031
	sim.g0Wrp1ar = 0x0000000F         // 4-bit fieldMask
	sim.g0Wrp1br = 0x0000000F

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	c0 := dap.TargetChipInfo{Family: "STM32C0", Name: "STM32C031", DevID: 0x453, FlashSizeKB: 32, OBKind: dap.OBKindSTM32G0}
	st, err := ApplyProtection(ctx, swd, c0, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeRange, StartSector: 0, EndSector: 3}, nil)
	if err != nil {
		t.Fatalf("STM32C031 apply protection: %v", err)
	}
	if st.MaxSectorIndex != 15 || st.RDPLevel != 1 || st.StartSector != 0 || st.EndSector != 3 || st.Mismatch != "" {
		t.Fatalf("STM32C031 protection mismatch: st=%+v wrp1ar=0x%08X", st, sim.g0Wrp1ar)
	}

	// Verify direct built-in flasher works cleanly on STM32C031!
	sim.g0FlashCR = (1 << 31) | (1 << 30)
	img, _ := flashalgo.ParseFirmwareBytes("c0.bin", []byte{0xAA, 0xBB, 0xCC, 0xDD, 0x11, 0x22, 0x33, 0x44}, 0x08000000)
	res, err := programDirectSTM32G0(ctx, swd, c0, FlashOptions{Image: img, EraseMode: EraseSector, Verify: true})
	if err != nil {
		t.Fatalf("STM32C031 direct flash: %v", err)
	}
	if !strings.Contains(res.AlgorithmUsed, "STM32C0") || !res.Verified {
		t.Fatalf("unexpected STM32C0 direct flash result: %+v", res)
	}
}
