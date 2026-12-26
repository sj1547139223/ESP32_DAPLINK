package flasher

import (
	"math/bits"
	"strings"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
)

// Option-byte layouts below follow ST reference manuals and OpenOCD's stm32f2x.c,
// stm32l4x.c and stm32h7x.c flash drivers.

func lowBits(n uint32) uint32 {
	if n >= 32 {
		return 0xFFFFFFFF
	}
	return (1 << n) - 1
}

// f4OptionLayout describes where the nWRP bits of an STM32F2/F4/F7 live.
type f4OptionLayout struct {
	isF7     bool
	bits     uint32 // nWRP bits per bank, starting at OPTCR bit 16
	dualBank bool   // bank 2 nWRP bits live in FLASH_OPTCR1
	note     string
}

const (
	f4OptcrDB1M   = 1 << 30
	f4OptcrSPRMOD = 1 << 31
	f7OptcrNDBANK = 1 << 29
)

func isSTM32F7(chip dap.TargetChipInfo) bool {
	switch chip.DevID {
	case 0x449, 0x451, 0x452:
		return true
	case 0:
		return strings.HasPrefix(chip.Family, "STM32F7")
	}
	return false
}

func stm32F4Layout(chip dap.TargetChipInfo, optcr uint32) f4OptionLayout {
	size := chip.FlashSizeKB
	if isSTM32F7(chip) {
		// On F7, FLASH_OPTCR1 holds BOOT_ADD0/1 and must never be written as WRP.
		l := f4OptionLayout{isF7: true, bits: 8}
		if (chip.DevID == 0x451 && (size == 0 || size > 1024)) || (chip.DevID == 0 && size > 1024) {
			l.bits = 12
		}
		if chip.DevID == 0x451 && optcr&f7OptcrNDBANK == 0 {
			l.note = "当前为双 Bank 模式 (nDBANK=0)：保护组 i 覆盖扇区 2i 和 2i+1。"
		}
		return l
	}
	switch chip.DevID {
	case 0x463: // F413/F423: 15 nWRP bits, single bank even at 1.5MB
		l := f4OptionLayout{bits: 15}
		if size == 0 || size > 1024 {
			l.note = "保护组 14 同时覆盖扇区 14 和 15。"
		}
		return l
	case 0x419, 0x434: // F42x/F43x, F469/F479
		return f4OptionLayout{bits: 12, dualBank: size == 0 || size > 1024 || optcr&f4OptcrDB1M != 0}
	case 0:
		return f4OptionLayout{bits: 12, dualBank: size > 1024}
	}
	return f4OptionLayout{bits: 12}
}

// g4Geometry describes the STM32C0/G0/G4/L4/WL/WB/L5/U5 pages that WRPxAR/WRPxBR page numbers refer to.
type g4Geometry struct {
	dualBank     bool
	pageKB       uint32
	pagesPerBank uint32
	fieldMask    uint32 // WRPxR page field width, from the line's maximum flash size
	allWRP       bool   // single-bank mode also uses WRP2AR/BR on bank 1
	hasWRPLock   bool   // STM32U5: WRPxyR bit 31 is UNLOCK (0 permanently locks the region!)
}

func g0g4MaxFlashKB(devID uint16) uint32 {
	switch devID {
	case 0x443, 0x453: // STM32C011, C031
		return 32
	case 0x44C, 0x466, 0x456: // STM32C051, G03/04, G05/06
		return 64
	case 0x493, 0x460, 0x468, 0x464: // STM32C071, G07/08, G43/44, L41/42
		return 128
	case 0x44D, 0x435, 0x497: // STM32C091/92, L43/44, WLE5/WL55
		return 256
	case 0x494: // STM32WB1x
		return 320
	case 0x467, 0x469, 0x479, 0x462, 0x496, 0x472, 0x455: // G0B/C, G47/48, G49/4A, L45/46, WB3x, L55/56, U53/54
		return 512
	case 0x415, 0x461, 0x471, 0x495: // L47/48, L49/4A, L4P/Q, WB5x
		return 1024
	case 0x470, 0x482: // L4R/S, U57/58
		return 2048
	case 0x481, 0x476: // U59/5A, U5F/5G
		return 4096
	}
	return 0
}

func g0g4BankGeometry(chip dap.TargetChipInfo, optr uint32) g4Geometry {
	devID := chip.DevID
	isG0 := chip.Family == "STM32G0" || (chip.OBKind == dap.OBKindSTM32G0 && chip.Family != "STM32C0")
	if devID == 0 && isG0 && chip.FlashSizeKB > 128 {
		devID = 0x467
	}
	maxKB := g0g4MaxFlashKB(devID)
	sizeKB := chip.FlashSizeKB
	if sizeKB == 0 {
		sizeKB = maxKB
	}
	isMax := chip.FlashSizeKB == 0 || (maxKB != 0 && chip.FlashSizeKB == maxKB)

	g := g4Geometry{pageKB: 2}
	switch devID {
	case 0x467: // G0B/C: OPTR.DUAL_BANK
		g.dualBank = optr&(1<<21) != 0
	case 0x469: // G47x/G48x: OPTR.DBANK; single-bank mode uses 4KB pages
		g.dualBank = optr&(1<<22) != 0
		if !g.dualBank {
			g.pageKB = 4
		}
		g.allWRP = !g.dualBank
	case 0x415, 0x461: // L47x/L49x: 1MB parts are always dual bank
		g.dualBank = sizeKB == 1024 || optr&(1<<21) != 0
	case 0x470, 0x471: // L4+: DBANK on max-size parts, DB1M/DB512K on smaller ones
		if isMax {
			g.dualBank = optr&(1<<22) != 0
		} else {
			g.dualBank = optr&(1<<21) != 0
		}
		g.pageKB = 8
		if g.dualBank {
			g.pageKB = 4
		}
		g.allWRP = !g.dualBank
	case 0x495, 0x496: // STM32WB5x / WB3x: single bank, 4KB pages
		g.pageKB = 4
	case 0x494, 0x497: // STM32WB1x / STM32WL: single bank, 2KB pages
		g.pageKB = 2
	case 0x472: // STM32L55/L56: DBANK(22) on 512K, DB256K(21) on 256K; 2KB when DBANK=1 else 4KB
		if optr&(1<<22) != 0 {
			g.pageKB = 2
		} else {
			g.pageKB = 4
		}
		if isMax {
			g.dualBank = optr&(1<<22) != 0
		} else {
			g.dualBank = optr&(1<<21) != 0
		}
		g.allWRP = !g.dualBank
	case 0x455, 0x482, 0x481, 0x476: // STM32U5: 8KB pages, max density always dual bank, WRPxyR.UNLOCK=bit31
		g.pageKB = 8
		g.dualBank = isMax || optr&(1<<21) != 0
		g.hasWRPLock = true
	case 0:
		switch chip.Family {
		case "STM32L4":
			g.dualBank = chip.FlashSizeKB == 1024
		case "STM32WB":
			if chip.FlashSizeKB != 320 && !strings.Contains(strings.ToUpper(chip.Name), "WB1") {
				g.pageKB = 4
			}
		case "STM32L5":
			if optr&(1<<22) != 0 {
				g.pageKB = 2
				g.dualBank = true
			} else {
				g.pageKB = 4
				g.dualBank = chip.FlashSizeKB > 0 && chip.FlashSizeKB <= 256 && optr&(1<<21) != 0
			}
			g.allWRP = !g.dualBank
		case "STM32U5":
			g.pageKB = 8
			g.dualBank = chip.FlashSizeKB == 0 || chip.FlashSizeKB >= 2048 || optr&(1<<21) != 0
			g.hasWRPLock = true
		}
	}

	banks := uint32(1)
	if g.dualBank {
		banks = 2
	}
	if maxKB != 0 {
		maxPagesPerBank := maxKB / g.pageKB / banks
		if maxPagesPerBank <= 1 {
			g.fieldMask = 1
		} else {
			// Use power-of-two bitmask covering [0..maxPagesPerBank-1] (handles e.g. WB1x 160 pages -> 0xFF).
			g.fieldMask = min(lowBits(uint32(bits.Len32(maxPagesPerBank-1))), 0xFF)
		}
	} else if chip.Family == "STM32L4" || chip.Family == "STM32WB" || (sizeKB != 0 && sizeKB/g.pageKB/banks > 128) {
		g.fieldMask = 0xFF
	} else {
		g.fieldMask = 0x7F
	}
	if sizeKB != 0 {
		g.pagesPerBank = sizeKB / g.pageKB / banks
	}
	if g.pagesPerBank == 0 {
		g.pagesPerBank = 64
		if chip.Family == "STM32L4" || chip.Family == "STM32U5" || chip.Family == "STM32WL" {
			g.pagesPerBank = 128
		} else if chip.Family == "STM32WB" {
			g.pagesPerBank = 256
		}
	}
	if g.pagesPerBank > g.fieldMask+1 {
		g.pagesPerBank = g.fieldMask + 1
	}
	return g
}

// h7Layout maps normalized mask bits onto the per-bank FLASH_WPSN registers.
type h7Layout struct {
	dualBank    bool
	bitsPerBank uint32 // mask bits per bank
	wpsnPerBit  uint32 // WPSN bits behind one mask bit
	note        string
}

func stm32H7Layout(chip dap.TargetChipInfo) h7Layout {
	devID := chip.DevID
	if devID == 0 {
		name := strings.ToUpper(chip.Name)
		switch {
		case strings.Contains(name, "H7A") || strings.Contains(name, "H7B"):
			devID = 0x480
		case strings.Contains(name, "H72") || strings.Contains(name, "H73"):
			devID = 0x483
		}
	}
	size := chip.FlashSizeKB
	var l h7Layout
	switch devID {
	case 0x483:
		l = h7Layout{}
	case 0x450, 0x480:
		l = h7Layout{dualBank: size != 128}
	default:
		l = h7Layout{dualBank: size > 1024}
	}
	bankKB := size
	if l.dualBank {
		bankKB = size / 2
	}

	if devID == 0x480 {
		// 8KB sectors, 4 per WPSN bit (32 bits per bank); group 2 WPSN bits so both banks fit in 32 mask bits.
		l.wpsnPerBit = 2
		l.bitsPerBank = 16
		if bankKB != 0 {
			l.bitsPerBank = max(bankKB/64, 1)
		}
		l.note = "STM32H7A3/B3：每个保护组覆盖 8 个 8KB 扇区 (64KB)。"
	} else {
		l.wpsnPerBit = 1
		l.bitsPerBank = 8
		if bankKB != 0 {
			l.bitsPerBank = max(bankKB/128, 1)
		}
	}
	l.bitsPerBank = min(l.bitsPerBank, 32/l.wpsnPerBit)
	if l.dualBank {
		l.bitsPerBank = min(l.bitsPerBank, 16)
	}
	return l
}

func (l h7Layout) wpsnMask() uint32 { return lowBits(l.bitsPerBank * l.wpsnPerBit) }

// protectedBits converts an active-low WPSN value into this bank's mask bits.
func (l h7Layout) protectedBits(wpsn uint32) uint32 {
	p := ^wpsn & l.wpsnMask()
	var out uint32
	for i := uint32(0); i < l.bitsPerBank; i++ {
		if p>>(i*l.wpsnPerBit)&lowBits(l.wpsnPerBit) != 0 {
			out |= 1 << i
		}
	}
	return out
}

// wpsnValue merges this bank's mask bits into a WPSN_PRG value, preserving reserved bits.
func (l h7Layout) wpsnValue(prg, bankMask uint32) uint32 {
	var protect uint32
	for i := uint32(0); i < l.bitsPerBank; i++ {
		if bankMask&(1<<i) != 0 {
			protect |= lowBits(l.wpsnPerBit) << (i * l.wpsnPerBit)
		}
	}
	return prg&^l.wpsnMask() | ^protect&l.wpsnMask()
}

// l0OptionLayout describes STM32L0 4KB sector write-protection bits across WRPR (and WRPR2 on 192KB Cat.5).
// Note: on STM32L0, WRPR bit=1 means write-protected (active-high).
type l0OptionLayout struct {
	sectors       uint32 // total 4KB sectors (up to 48 on 192KB Cat.5)
	groups        uint32 // normalized mask bits (<=32)
	sectorsPerBit uint32 // 1 for <=128KB, 2 for 192KB
	hasWRPR2      bool
	note          string
}

func stm32L0Layout(chip dap.TargetChipInfo) l0OptionLayout {
	sizeKB := chip.FlashSizeKB
	if sizeKB == 0 {
		switch chip.DevID {
		case 0x457:
			sizeKB = 16
		case 0x425:
			sizeKB = 32
		case 0x417:
			sizeKB = 64
		case 0x447:
			sizeKB = 192
		default:
			sizeKB = 64
		}
	}
	sectors := max(sizeKB/4, 1)
	if sectors > 48 {
		sectors = 48
	}
	if sectors <= 32 {
		return l0OptionLayout{
			sectors:       sectors,
			groups:        sectors,
			sectorsPerBit: 1,
		}
	}
	return l0OptionLayout{
		sectors:       sectors,
		groups:        (sectors + 1) / 2,
		sectorsPerBit: 2,
		hasWRPR2:      true,
		note:          "STM32L0 192KB：每个保护组覆盖 2 个 4KB 扇区 (8KB)。",
	}
}

func (l l0OptionLayout) validMask() uint32 { return lowBits(l.groups) }

func (l l0OptionLayout) protectedMask(wrpr1, wrpr2 uint32) uint32 {
	if l.sectorsPerBit == 1 {
		return wrpr1 & lowBits(l.sectors)
	}
	raw := uint64(wrpr1) | (uint64(wrpr2&0xFFFF) << 32)
	var out uint32
	for i := uint32(0); i < l.groups; i++ {
		if (raw>>(i*2))&0x3 != 0 {
			out |= 1 << i
		}
	}
	return out
}

func (l l0OptionLayout) toWRPR(protectMask uint32) (uint32, uint32) {
	if l.sectorsPerBit == 1 {
		return protectMask & lowBits(l.sectors), 0
	}
	var raw uint64
	for i := uint32(0); i < l.groups; i++ {
		if protectMask&(1<<i) != 0 {
			raw |= uint64(0x3) << (i * 2)
		}
	}
	raw &= (uint64(1) << l.sectors) - 1
	return uint32(raw & 0xFFFFFFFF), uint32((raw >> 32) & 0xFFFF)
}

// cw32Layout describes verified WHXY CW32 Flash / SYSCTRL / ISP protection registers.
type cw32Layout struct {
	supported   bool
	familyLabel string
	sysAhbEn    uint32
	ahbEnKey    uint32 // 0x5A5A0000 on CW32L01x, 0 on CW32F030
	flashBase   uint32 // 0x40022000
	secPos      uint32 // FLASH_CR1.SECURITY bit offset: 5 on CW32L010/L011/L012, 6 on CW32F030
	ispRdpAddr  uint32 // 0x4000431C on CW32L01x, 0x4001031C on CW32F030
	ispTrigAddr uint32 // 0x40004370 on CW32L01x, 0x40010370 on CW32F030
	groups      uint32 // PAGELOCK groups (4KB = 8x512B pages per bit; 16 for 64KB, 8 for 32KB)
}

func cw32OptionLayout(chip dap.TargetChipInfo) cw32Layout {
	id := strings.ToUpper(chip.Name + " " + chip.Family)
	groups := uint32(16)
	if chip.FlashSizeKB > 0 && chip.FlashSizeKB <= 32 {
		groups = max(chip.FlashSizeKB/4, 1)
	}
	switch {
	case strings.Contains(id, "CW32F030") || strings.Contains(id, "CW32F0"):
		return cw32Layout{
			supported:   true,
			familyLabel: "CW32F030",
			sysAhbEn:    0x40010030,
			ahbEnKey:    0,
			flashBase:   0x40022000,
			secPos:      6,
			ispRdpAddr:  0x4001031C,
			ispTrigAddr: 0x40010370,
			groups:      groups,
		}
	case strings.Contains(id, "CW32L010") || strings.Contains(id, "CW32L011") || strings.Contains(id, "CW32L012") ||
		(strings.Contains(id, "CW32L0") && !strings.Contains(id, "L031") && !strings.Contains(id, "L052") && !strings.Contains(id, "L083")):
		return cw32Layout{
			supported:   true,
			familyLabel: "CW32L01x",
			sysAhbEn:    0x40004030,
			ahbEnKey:    0x5A5A0000,
			flashBase:   0x40022000,
			secPos:      5,
			ispRdpAddr:  0x4000431C,
			ispTrigAddr: 0x40004370,
			groups:      groups,
		}
	default:
		return cw32Layout{supported: false}
	}
}
