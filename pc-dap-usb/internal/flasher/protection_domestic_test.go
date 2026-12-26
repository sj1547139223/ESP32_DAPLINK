package flasher

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
)

func TestAT32ProtectionAllSeriesAndFAPHLBlock(t *testing.T) {
	// 1. AT32F435 (FLASH @ 0x40023C00, CRM @ 0x40023800, USD @ 0x1FFFC000, EOPB0 + EPPS1)
	t.Run("AT32F435_USD_EOPB0_EPPS1", func(t *testing.T) {
		var (
			crmCtrl   uint32 = 0 // HICK initially off to verify enableAT32HICK!
			flashCtrl uint32 = 1 << 7
			flashSts  uint32
			flashUSD  uint32 // bit 1 = FAP
			epps0     uint32 = 0xFFFFFFFF
			epps1     uint32 = 0xFFFFFFFF
			lastKey   uint32
			lastUKey  uint32
			usdMem    = make([]byte, 32)
		)
		for i := range usdMem {
			usdMem[i] = 0xFF
		}
		binary.LittleEndian.PutUint16(usdMem[0:2], 0x5AA5)   // FAP disabled
		binary.LittleEndian.PutUint16(usdMem[16:18], 0x05FA) // EOPB0 default

		sim := newSimSTM32G0()
		sim.readHook = func(addr uint32) (uint32, bool) {
			switch {
			case addr == 0x40023800:
				return crmCtrl, true
			case addr == 0x40023C0C:
				return flashSts, true
			case addr == 0x40023C10:
				return flashCtrl, true
			case addr == 0x40023C1C:
				return flashUSD, true
			case addr == 0x40023C20:
				return epps0, true
			case addr == 0x40023C2C:
				return epps1, true
			case addr >= 0x1FFFC000 && addr+4 <= 0x1FFFC020:
				off := addr - 0x1FFFC000
				return binary.LittleEndian.Uint32(usdMem[off : off+4]), true
			}
			return 0, false
		}
		sim.writeHook = func(addr, val uint32) bool {
			switch {
			case addr == 0x40023800:
				crmCtrl = val
				if val&(1<<1) != 0 {
					crmCtrl |= 1 << 0 // HICKSTBL ready
				}
				return true
			case addr == 0x40023C04:
				if lastKey == 0x45670123 && val == 0xCDEF89AB {
					flashCtrl &^= 1 << 7
				}
				lastKey = val
				return true
			case addr == 0x40023C08:
				if lastUKey == 0x45670123 && val == 0xCDEF89AB {
					flashCtrl |= 1 << 9
				}
				lastUKey = val
				return true
			case addr == 0x40023C0C:
				flashSts &^= val
				return true
			case addr == 0x40023C10:
				flashCtrl = val
				if val&(1<<5) != 0 && val&(1<<6) != 0 { // USDERS | ERSTR
					for i := range usdMem {
						usdMem[i] = 0xFF
					}
					flashSts |= 1 << 5
				}
				return true
			case addr >= 0x1FFFC000 && addr < 0x1FFFC020:
				// WriteMem16 broadcasts hw | hw<<16; store low 16 bits at aligned halfword offset.
				off := addr - 0x1FFFC000
				hw := uint16(val & 0xFFFF)
				binary.LittleEndian.PutUint16(usdMem[off:off+2], hw)
				// Reflect programmed USD into status registers upon reload
				if off == 0 {
					if hw == 0x5AA5 {
						flashUSD &^= 1 << 1
					} else {
						flashUSD |= 1 << 1
					}
				}
				if off >= 8 && off < 16 {
					epps0 = uint32(usdMem[8]) | uint32(usdMem[10])<<8 | uint32(usdMem[12])<<16 | uint32(usdMem[14])<<24
				}
				if off >= 20 && off < 28 {
					epps1 = uint32(usdMem[20]) | uint32(usdMem[22])<<8 | uint32(usdMem[24])<<16 | uint32(usdMem[26])<<24
				}
				flashSts |= 1 << 5
				return true
			case addr == dap.RegAIRCR:
				// Reload USD status on reset
				if binary.LittleEndian.Uint16(usdMem[0:2]) == 0x5AA5 {
					flashUSD &^= 1 << 1
				} else {
					flashUSD |= 1 << 1
				}
				return true
			}
			return false
		}

		swd := dap.NewClient(sim)
		ctx := context.Background()
		_, _ = swd.ConnectSWD(ctx, 2_000_000)
		chip := dap.TargetChipInfo{Family: "AT32F435", Name: "AT32F435ZMT7", DbgIDCode: 0x70084540, OBKind: dap.OBKindAT32}

		// Enable Level 1 + protect all sectors (both EPPS0 & EPPS1!)
		st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeAll}, nil)
		if err != nil {
			t.Fatalf("ApplyProtection AT32F435 L1+All: %v", err)
		}
		if crmCtrl&(1<<1) == 0 {
			t.Fatalf("expected HICK to be enabled before AT32 USD erase/program")
		}
		if st.RDPLevel != 1 || !st.WRPActive || st.ProtectMask != 0xFFFFFFFF {
			t.Fatalf("unexpected AT32F435 status after L1+All: %+v", st)
		}
		if epps1&0x7FFFFFFF != 0 {
			t.Fatalf("expected EPPS1 bits 0..30 cleared (protected), got 0x%08X", epps1)
		}
		if gotEopb0 := binary.LittleEndian.Uint16(usdMem[16:18]); gotEopb0 != 0x05FA {
			t.Fatalf("expected EOPB0 preserved as 0x05FA, got 0x%04X", gotEopb0)
		}

		// Unlock Level 1 -> Level 0: restores EOPB0 & writes 0x5AA5
		st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeNone}, nil)
		if err != nil {
			t.Fatalf("ApplyProtection AT32F435 L0: %v", err)
		}
		if st.RDPLevel != 0 || st.RDPActive {
			t.Fatalf("expected AT32F435 unlocked, got %+v", st)
		}
		if gotEopb0 := binary.LittleEndian.Uint16(usdMem[16:18]); gotEopb0 != 0x05FA {
			t.Fatalf("expected EOPB0 restored on FAP unlock, got 0x%04X", gotEopb0)
		}
	})

	// 2. AT32F421 FAP High Level (bit 26 = 0xCC permanent lock) MUST be reported Level 2 & blocked!
	t.Run("AT32F421_BlockFAPHighLevel", func(t *testing.T) {
		sim := newSimSTM32G0()
		sim.readHook = func(addr uint32) (uint32, bool) {
			switch addr {
			case 0x4002201C:
				return (1 << 26) | (1 << 1), true // FAP_HL | FAP
			case 0x40022020:
				return 0xFFFFFFFF, true
			}
			return 0, false
		}
		swd := dap.NewClient(sim)
		ctx := context.Background()
		_, _ = swd.ConnectSWD(ctx, 2_000_000)
		chip := dap.TargetChipInfo{Family: "AT32F421", Name: "AT32F421C8T7", DbgIDCode: 0x500201C0, OBKind: dap.OBKindAT32}
		st, err := ReadProtection(ctx, swd, chip)
		if err != nil || st.RDPLevel != 2 {
			t.Fatalf("expected AT32F421 FAP_HL -> Level 2, got st=%+v err=%v", st, err)
		}
		if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil); err == nil || !strings.Contains(err.Error(), "FAP High Level") {
			t.Fatalf("expected permanent FAP_HL error, got %v", err)
		}
	})
}

func TestN32WordOnlyOptionBytesAndOBBase(t *testing.T) {
	for _, tc := range []struct {
		name     string
		chip     dap.TargetChipInfo
		obBase   uint32
		wantBits uint32
	}{
		{"N32G455", dap.TargetChipInfo{Family: "N32G45x", Name: "N32G455RE", OBKind: dap.OBKindN32}, 0x1FFFF800, 32},
		{"N32G031", dap.TargetChipInfo{Family: "N32G031", Name: "N32G031C8", OBKind: dap.OBKindN32}, 0x1FFFF600, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				ctrl      uint32 = 1 << 7
				sts       uint32
				obr       uint32 = 0x0000001C // Level 0, default USER bits
				wrp       uint32 = 0xFFFFFFFF
				lastKey   uint32
				lastOKey  uint32
				obWords   = map[uint32]uint32{}
				wroteRDP2 bool
			)
			obWords[tc.obBase+0x00] = 0x00FF5AA5
			obWords[tc.obBase+0x04] = 0xFFFFFFFF

			sim := newSimSTM32G0()
			sim.readHook = func(addr uint32) (uint32, bool) {
				switch addr {
				case 0x4002200C:
					return sts, true
				case 0x40022010:
					return ctrl, true
				case 0x4002201C:
					return obr, true
				case 0x40022020:
					return wrp, true
				}
				if v, ok := obWords[addr]; ok {
					return v, true
				}
				return 0, false
			}
			sim.writeHook = func(addr, val uint32) bool {
				switch addr {
				case 0x40022004:
					if lastKey == 0x45670123 && val == 0xCDEF89AB {
						ctrl &^= 1 << 7
					}
					lastKey = val
					return true
				case 0x40022008:
					if lastOKey == 0x45670123 && val == 0xCDEF89AB {
						ctrl |= 1 << 9
					}
					lastOKey = val
					return true
				case 0x4002200C:
					sts &^= val
					return true
				case 0x40022010:
					ctrl = val
					if val&(1<<5) != 0 && val&(1<<6) != 0 { // OPTER | START
						obWords = map[uint32]uint32{}
						wrp = 0xFFFFFFFF
						sts |= 1 << 5
					}
					return true
				}
				if addr >= tc.obBase && addr < tc.obBase+0x14 {
					if addr == tc.obBase+0x10 {
						wroteRDP2 = true
					}
					obWords[addr] = val
					if addr == tc.obBase+0x00 {
						if (val & 0xFF) == 0xA5 {
							obr &^= 1 << 1
						} else {
							obr |= 1 << 1
						}
					}
					if addr == tc.obBase+0x08 {
						w0 := val & 0xFF
						w1 := (val >> 16) & 0xFF
						wrp = (wrp & 0xFFFF0000) | w0 | (w1 << 8)
					}
					if addr == tc.obBase+0x0C {
						w2 := val & 0xFF
						w3 := (val >> 16) & 0xFF
						wrp = (wrp & 0x0000FFFF) | (w2 << 16) | (w3 << 24)
					}
					sts |= 1 << 5
					return true
				}
				return false
			}

			swd := dap.NewClient(sim)
			ctx := context.Background()
			_, _ = swd.ConnectSWD(ctx, 2_000_000)

			// Program Level 1 + WRP mask 0x000F
			st, err := ApplyProtection(ctx, swd, tc.chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeMask, ProtectMask: 0x000F}, nil)
			if err != nil {
				t.Fatalf("ApplyProtection %s L1: %v", tc.name, err)
			}
			if wroteRDP2 {
				t.Fatalf("N32 driver must NEVER write OB->RDP2 (+0x10)!")
			}
			if st.RDPLevel != 1 || st.ProtectMask != 0x000F || st.MaxSectorIndex != tc.wantBits-1 {
				t.Fatalf("unexpected %s status: %+v", tc.name, st)
			}
			if got := obWords[tc.obBase+0x00]; (got & 0xFF) != 0x00 {
				t.Fatalf("expected USER_RDP low byte 0x00, got 0x%08X", got)
			}

			// Unlock back to Level 0 + WRP none -> must write 0x00A5 in low 16 bits of USER_RDP
			st, err = ApplyProtection(ctx, swd, tc.chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeNone}, nil)
			if err != nil {
				t.Fatalf("ApplyProtection %s L0: %v", tc.name, err)
			}
			if st.RDPLevel != 0 || st.WRPActive {
				t.Fatalf("expected %s unlocked, got %+v", tc.name, st)
			}
			if got := obWords[tc.obBase+0x00]; (got & 0xFFFF) != 0x00A5 {
				t.Fatalf("expected N32 Level 0 USER_RDP[15:0]=0x00A5, got 0x%08X", got)
			}

			// Permanent RDP2 (OBR bit 31) must be detected and rejected!
			obr |= 1 << 31
			if _, err := ApplyProtection(ctx, swd, tc.chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil); err == nil || !strings.Contains(err.Error(), "RDP2") {
				t.Fatalf("expected N32 RDP2 rejection, got %v", err)
			}
		})
	}
}

func TestHK32F030MPerByteOptionErase(t *testing.T) {
	var (
		cr           uint32 = 1 << 7
		sr           uint32
		ar           uint32
		obr          uint32
		wrpr         uint32 = 0xFFFFFFFF
		lastKey      uint32
		lastOKey     uint32
		erasedAddrs  []uint32
		writtenOBHWs = map[uint32]uint16{}
	)
	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x4002200C:
			return sr, true
		case 0x40022010:
			return cr, true
		case 0x4002201C:
			return obr, true
		case 0x40022020:
			return wrpr, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x40022004:
			if lastKey == 0x45670123 && val == 0xCDEF89AB {
				cr &^= 1 << 7
			}
			lastKey = val
			return true
		case 0x40022008:
			if lastOKey == 0x45670123 && val == 0xCDEF89AB {
				cr |= 1 << 9
			}
			lastOKey = val
			return true
		case 0x4002200C:
			sr &^= val
			return true
		case 0x40022014:
			ar = val
			return true
		case 0x40022010:
			cr = val
			if val&(1<<5) != 0 && val&(1<<6) != 0 { // per-byte OPTER | STRT
				erasedAddrs = append(erasedAddrs, ar)
				sr |= 1 << 5
			}
			return true
		}
		if addr >= 0x1FFFF800 && addr < 0x1FFFF810 {
			hw := uint16(val & 0xFFFF)
			writtenOBHWs[addr] = hw
			if addr == 0x1FFFF800 {
				if (hw & 0xFF) == 0xAA {
					obr &^= 0x06
				} else {
					obr = (obr &^ 0x06) | 0x02 // Level 1
				}
			}
			if addr >= 0x1FFFF808 {
				idx := (addr - 0x1FFFF808) / 2
				shift := idx * 8
				wrpr = (wrpr &^ (0xFF << shift)) | (uint32(hw&0xFF) << shift)
			}
			sr |= 1 << 5
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "HK32F030M", Name: "HK32F030MF4P6", OBKind: dap.OBKindHK32}

	st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeMask, ProtectMask: 0x0003}, nil)
	if err != nil {
		t.Fatalf("ApplyProtection HK32F030M: %v", err)
	}
	// Verify per-byte erase touched all 8 WRP bytes + 2 RDP bytes = 10 FLASH->AR addresses!
	if len(erasedAddrs) != 10 {
		t.Fatalf("expected 10 per-byte OPTER erases (8 WRP + 2 RDP), got %d: %X", len(erasedAddrs), erasedAddrs)
	}
	if writtenOBHWs[0x1FFFF800] != 0x44BB { // 0xBB + ~0xBB(0x44)<<8
		t.Fatalf("expected HK32F030M Level 1 RDP halfword 0x44BB, got 0x%04X", writtenOBHWs[0x1FFFF800])
	}
	if st.RDPLevel != 1 || st.ProtectMask != 0x0003 {
		t.Fatalf("unexpected HK32F030M status: %+v", st)
	}
}

func TestMM32ProtectionAndSPINGuard(t *testing.T) {
	sim := newSimSTM32G0()
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x4002201C:
			return 0x00000000, true
		case 0x40022020:
			return 0xFFFFFFF0, true // groups 0..3 protected
		case 0x1FFE0000:
			return 0xFFFFFFFF, true
		}
		return 0, false
	}
	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	spinChip := dap.TargetChipInfo{Family: "MM32SPIN", Name: "MM32SPIN05", OBKind: dap.OBKindMM32}
	st, err := ReadProtection(ctx, swd, spinChip)
	if err != nil || !st.Supported || st.ProtectMask != 0x0F || st.RDPLevel != 0 {
		t.Fatalf("unexpected MM32SPIN05 status: %+v err=%v", st, err)
	}
	// MM32SPIN RDP uses separate 0x1FFE0000 area -> must safely block automatic RDP modification!
	if _, err := ApplyProtection(ctx, swd, spinChip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil); err == nil || !strings.Contains(err.Error(), "0x1FFE0000") {
		t.Fatalf("expected MM32SPIN 0x1FFE0000 safety block, got %v", err)
	}
}

func TestHC32M4AndHC32M0ProtectionDrivers(t *testing.T) {
	// 1. HC32F460 EFM FAPRT + FPMTSW/FPMTEW window protection + OTP RDP guard
	t.Run("HC32F460_EFM_Window", func(t *testing.T) {
		var (
			faprtUnlocked bool
			lastFaprt     uint32
			fpmtsw        uint32
			fpmtew        uint32
		)
		sim := newSimSTM32G0()
		sim.readHook = func(addr uint32) (uint32, bool) {
			switch addr {
			case 0x40010400:
				if faprtUnlocked {
					return 1, true
				}
				return 0, true
			case 0x4001040C, 0x40010410:
				return 0x100, true
			case 0x40010420:
				return fpmtsw, true
			case 0x40010424:
				return fpmtew, true
			}
			return 0, false
		}
		sim.writeHook = func(addr, val uint32) bool {
			switch addr {
			case 0x40010400:
				if lastFaprt == 0x0123 && val == 0x3210 {
					faprtUnlocked = true
				} else if val != 0x0123 {
					faprtUnlocked = false
				}
				lastFaprt = val
				return true
			case 0x40010420:
				if faprtUnlocked {
					fpmtsw = val
				}
				return true
			case 0x40010424:
				if faprtUnlocked {
					fpmtew = val
				}
				return true
			}
			return false
		}

		swd := dap.NewClient(sim)
		ctx := context.Background()
		_, _ = swd.ConnectSWD(ctx, 2_000_000)
		chip := dap.TargetChipInfo{Family: "HC32F460", Name: "HC32F460JE", FlashBase: 0, FlashSizeKB: 512, OBKind: dap.OBKindHC32M4}

		// Protect sectors 1..3 (0x2000..0x8000)
		st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeRange, StartSector: 1, EndSector: 3}, nil)
		if err != nil {
			t.Fatalf("ApplyProtection HC32F460 WRP range: %v", err)
		}
		if fpmtsw != 0x2000 || fpmtew != 0x8000 || faprtUnlocked {
			t.Fatalf("expected FPMTSW=0x2000 FPMTEW=0x8000 and FAPRT relocked, got 0x%X 0x%X unlocked=%v", fpmtsw, fpmtew, faprtUnlocked)
		}
		if !st.WRPActive || st.StartSector != 1 || st.EndSector != 3 {
			t.Fatalf("unexpected HC32F460 readback: %+v", st)
		}

		// RDP must be safely blocked so OTP/ICG is never accidentally bricked!
		if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil); err == nil || !strings.Contains(err.Error(), "OTP") {
			t.Fatalf("expected HC32F460 OTP safety block, got %v", err)
		}
	})

	// 2. HC32L136 M0P_FLASH BYPASS (0x5A5A -> 0xA5A5) + SLOCK
	t.Run("HC32L136_BYPASS_SLOCK", func(t *testing.T) {
		var (
			bypassState int
			slock       uint32 // reset default = 0 (all locked)
		)
		sim := newSimSTM32G0()
		sim.readHook = func(addr uint32) (uint32, bool) {
			switch addr {
			case 0x40020020:
				return 0, true
			case 0x40020030:
				return slock, true
			}
			return 0, false
		}
		sim.writeHook = func(addr, val uint32) bool {
			switch addr {
			case 0x4002002C:
				if val == 0x5A5A {
					bypassState = 1
				} else if val == 0xA5A5 && bypassState == 1 {
					bypassState = 2
				} else {
					bypassState = 0
				}
				return true
			case 0x40020030:
				if bypassState == 2 {
					slock = val
				}
				bypassState = 0
				return true
			default:
				bypassState = 0 // Any intervening write breaks BYPASS!
			}
			return false
		}

		swd := dap.NewClient(sim)
		ctx := context.Background()
		_, _ = swd.ConnectSWD(ctx, 2_000_000)
		chip := dap.TargetChipInfo{Family: "HC32L136", Name: "HC32L136K8", FlashBase: 0, FlashSizeKB: 64, OBKind: dap.OBKindHC32M0}

		st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeMask, ProtectMask: 0x0000000F}, nil)
		if err != nil {
			t.Fatalf("ApplyProtection HC32L136 SLOCK: %v", err)
		}
		if slock != 0xFFFFFFF0 || st.ProtectMask != 0x0000000F {
			t.Fatalf("expected SLOCK=0xFFFFFFF0 ProtectMask=0x0F, got slock=0x%08X st=%+v", slock, st)
		}
		if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil); err == nil || !strings.Contains(err.Error(), "ISP") {
			t.Fatalf("expected HC32M0 ISP safety block, got %v", err)
		}
	})
}

func TestAGM32GuardAndDeclarativeJSONProtectionProfiles(t *testing.T) {
	sim := newSimSTM32G0()
	var (
		regKey  uint32
		regStat uint32 = 0xAA // 0xAA = Level 0, 0x55 = Level 1
		regWrp  uint32 = 0xFFFFFFFF
	)
	sim.readHook = func(addr uint32) (uint32, bool) {
		switch addr {
		case 0x40023C14:
			return regStat, true
		case 0x40023C20:
			return regWrp, true
		}
		return 0, false
	}
	sim.writeHook = func(addr, val uint32) bool {
		switch addr {
		case 0x40023C08:
			regKey = val
			return true
		case 0x40023C14:
			if regKey == 0x08192A3B {
				regStat = val
			}
			return true
		}
		return false
	}

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	// 1. Built-in AGM32PF100 without profile: refuses blind writes cleanly!
	agmChip := dap.TargetChipInfo{Vendor: "AGM Micro", Family: "AGM32PF", Name: "AGM32PF100", OBKind: dap.OBKindAGM32}
	st, err := ReadProtection(ctx, swd, agmChip)
	if err != nil || st.Supported {
		t.Fatalf("expected AGM32 without profile to be non-destructive unsupported, got st=%+v err=%v", st, err)
	}
	if _, err := ApplyProtection(ctx, swd, agmChip, ProtectionPatch{RDP: RDPModeLevel1}, nil); err == nil {
		t.Fatalf("expected AGM32 without profile to refuse blind register write")
	}

	// 2. Built-in AG32VF407 RISC-V awareness
	ag32vf := dap.TargetChipInfo{Vendor: "AGM Micro", Family: "AG32VF", Name: "AG32VF407", CoreName: "RISC-V + FPGA", OBKind: dap.OBKindAGM32}
	if _, err := ApplyProtection(ctx, swd, ag32vf, ProtectionPatch{RDP: RDPModeLevel1}, nil); err == nil || !strings.Contains(err.Error(), "RISC-V") {
		t.Fatalf("expected AG32VF RISC-V notice, got %v", err)
	}

	// 3. Save a declarative JSON profile for AGM32PF100 into a temp protections dir and run end-to-end!
	profDir := t.TempDir()
	validJSON := []byte(`{
		"id": "agm32pf100-custom",
		"name": "AGM32PF100 Custom Option Profile",
		"mode": "registers",
		"match": { "chipNames": ["AGM32PF100"] },
		"read": {
			"rdpReg": "0x40023C14",
			"rdpShift": 0,
			"rdpMask": "0xFF",
			"level0Value": "0xAA",
			"level1Value": "0x55",
			"level2Value": "0xCC",
			"wrpReg": "0x40023C20",
			"wrpActiveLow": true,
			"wrpValidMask": "0xFFFF"
		},
		"level1Steps": [
			{"op": "write32", "addr": "0x40023C08", "value": "0x08192A3B"},
			{"op": "write32", "addr": "0x40023C14", "value": "0x55"}
		],
		"level0Steps": [
			{"op": "write32", "addr": "0x40023C08", "value": "0x08192A3B"},
			{"op": "write32", "addr": "0x40023C14", "value": "0xAA"}
		]
	}`)
	if _, err := SaveProtectionProfile(profDir, validJSON); err != nil {
		t.Fatalf("SaveProtectionProfile: %v", err)
	}

	st, err = ReadProtectionWithProfiles(ctx, swd, agmChip, profDir)
	if err != nil || !st.Supported || st.RDPLevel != 0 {
		t.Fatalf("ReadProtectionWithProfiles initial: st=%+v err=%v", st, err)
	}
	st, err = ApplyProtectionWithProfiles(ctx, swd, agmChip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeKeep}, nil, nil, profDir)
	if err != nil || st.RDPLevel != 1 || !st.RDPActive {
		t.Fatalf("ApplyProtectionWithProfiles L1: st=%+v err=%v", st, err)
	}
	st, err = ApplyProtectionWithProfiles(ctx, swd, agmChip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil, nil, profDir)
	if err != nil || st.RDPLevel != 0 || st.RDPActive {
		t.Fatalf("ApplyProtectionWithProfiles L0: st=%+v err=%v", st, err)
	}

	// 4. Safety guard: profile containing 0xCC permanent lockout MUST be rejected at validation time!
	badRegJSON := []byte(`{
		"id": "bad-l2",
		"mode": "registers",
		"match": { "chipNames": ["AGM32PF100"] },
		"level1Steps": [{"op": "write32", "addr": "0x40023C14", "value": "0xCC"}]
	}`)
	if _, err := SaveProtectionProfile(profDir, badRegJSON); err == nil {
		t.Fatalf("expected SaveProtectionProfile to reject 0xCC write step")
	}
	badFlmJSON := []byte(`{
		"id": "bad-flm-l2",
		"mode": "opt_flm",
		"match": { "chipNames": ["AGM32PF100"] },
		"optFlm": { "algoFileName": "AGM_OPT.FLM", "level1Hex": "CC 33 FF 00" }
	}`)
	if _, err := SaveProtectionProfile(profDir, badFlmJSON); err == nil {
		t.Fatalf("expected SaveProtectionProfile to reject 0xCC in opt_flm level1Hex")
	}

	// 5. MergeChipOverride: explicit HK32F030M selection overrides generic STM32F0 probe!
	probed := dap.TargetChipInfo{Vendor: "STMicroelectronics", Family: "STM32F0", Name: "STM32F030", OBKind: dap.OBKindSTM32F1}
	hkOv := &dap.TargetChipInfo{Vendor: "HKMicrochip (航顺)", Family: "HK32F030M", Name: "HK32F030M", OBKind: dap.OBKindHK32}
	MergeChipOverride(&probed, hkOv)
	if probed.OBKind != dap.OBKindHK32 || probed.Family != "HK32F030M" {
		t.Fatalf("expected MergeChipOverride to apply HK32F030M override, got %+v", probed)
	}
}
