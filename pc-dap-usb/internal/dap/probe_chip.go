package dap

import (
	"context"
	"encoding/binary"
	"fmt"
	"strings"
)

// OptionByteKind identifies the native Option-Byte / Read-Write Protection controller architecture.
type OptionByteKind string

const (
	OBKindNone    OptionByteKind = "none"    // Use custom *_OPT.FLM or external JSON protection profile if available
	OBKindSTM32F1 OptionByteKind = "stm32f1" // STM32F0/F1/F3, GD32F10x/F30x, APM32F1, CH32F103 (0x1FFFF800 halfwords)
	OBKindSTM32F4 OptionByteKind = "stm32f4" // STM32F2/F4/F7, GD32F4xx, APM32F4xx (0x40023C14 FLASH_OPTCR)
	OBKindSTM32G0 OptionByteKind = "stm32g0" // STM32G0/C0 (0x40022020 FLASH_OPTR + WRP1AR/WRP1BR)
	OBKindSTM32G4 OptionByteKind = "stm32g4" // STM32G4/L4 (0x40022020 FLASH_OPTR + WRP1AR/WRP1BR)
	OBKindSTM32WL OptionByteKind = "stm32wl" // STM32WL/WB (0x58004020 FLASH_OPTR + WRP1AR/WRP1BR)
	OBKindSTM32L0 OptionByteKind = "stm32l0" // STM32L0 (0x4002201C FLASH_OPTR + 0x1FF80000 complementary NVM words)
	OBKindSTM32U5 OptionByteKind = "stm32u5" // STM32U5/L5 (0x40022040 FLASH_OPTR + NSCR/NSSR + WRP1/2)
	OBKindSTM32H7 OptionByteKind = "stm32h7" // STM32H7 (0x5200201C FLASH_OPTSR_CUR/PRG + WPSN)
	OBKindPY32F0  OptionByteKind = "py32f0"  // Puya PY32F002A/F003/F030 (0x40022020 OPTR + WRPR)
	OBKindCW32    OptionByteKind = "cw32"    // WHXY CW32L010/L011/L012/F030 (0x40022000 CR1.SECURITY + PAGELOCK + ISP)
	OBKindNRF52   OptionByteKind = "nrf52"   // Nordic nRF52 (UICR.APPROTECT + BPROT)
	OBKindAT32    OptionByteKind = "at32"    // Artery AT32F403A/F407/F413/F415/F421/F423/F425/F435/F437/WB415 (USD FAP/EPP)
	OBKindN32     OptionByteKind = "n32"     // Nationstech/NSING N32G45x/G43x/L40x/G430/G031 (32-bit word OB writes)
	OBKindHC32M4  OptionByteKind = "hc32m4"  // HDSC/XHSC HC32F460/F4A0 (CM_EFM @ 0x40010400 FAPRT + FPMTSW/FPMTEW)
	OBKindHC32M0  OptionByteKind = "hc32m0"  // HDSC/XHSC HC32L13x/L19x/F003/F005/F030/L110 (M0P_FLASH @ 0x40020000 BYPASS + SLOCK)
	OBKindMM32    OptionByteKind = "mm32"    // MindMotion MM32F103/F031/L0/F3270/F0140/SPIN (0x40022000 + 0x1FFFF800)
	OBKindHK32    OptionByteKind = "hk32"    // HKMicrochip HK32F030M (per-byte OPTER) / HK32F030 / HK32F103
	OBKindAGM32   OptionByteKind = "agm32"   // AGM Micro AGM32PF100/PF200 (ARM Cortex-M4F; supports custom profile / *_OPT.FLM)
)

// TargetChipInfo holds auto-detected MCU identification, memory defaults, and protection driver type.
type TargetChipInfo struct {
	DPIDR        uint32         `json:"dpidr"`
	CPUID        uint32         `json:"cpuid"`
	DbgIDCode    uint32         `json:"dbgIdCode"`
	DevID        uint16         `json:"devId"`
	RevID        uint16         `json:"revId"`
	CoreName     string         `json:"coreName"`
	Vendor       string         `json:"vendor"`
	Family       string         `json:"family"`
	Name         string         `json:"name"`
	FlashBase    uint32         `json:"flashBase"`
	FlashSizeKB  uint32         `json:"flashSizeKB"`
	RAMBase      uint32         `json:"ramBase"`
	RAMSize      uint32         `json:"ramSize"`
	OBKind       OptionByteKind `json:"obKind"`
	AlgoKeywords []string       `json:"algoKeywords"`
}

func (c *Client) readMem32Safe(ctx context.Context, addr uint32) (uint32, bool) {
	v, err := c.ReadMem32(ctx, addr)
	if err != nil {
		c.ClearStickyErrors(ctx)
		return 0, false
	}
	return v, true
}

func (c *Client) readMem16Safe(ctx context.Context, addr uint32) (uint16, bool) {
	v, err := c.ReadMem16(ctx, addr)
	if err != nil {
		c.ClearStickyErrors(ctx)
		return 0, false
	}
	return v, true
}

// IdentifyTarget reads DPIDR, Cortex-M CPUID, and vendor DBGMCU / FICR registers to identify the connected MCU.
// Works safely even when the target chip has Read Protection (RDP Level 1) enabled!
func (c *Client) IdentifyTarget(ctx context.Context) (TargetChipInfo, error) {
	info := TargetChipInfo{
		DPIDR:     c.dpidr,
		Vendor:    "ARM",
		Family:    "Cortex-M",
		Name:      "Generic ARM Cortex-M",
		FlashBase: 0x08000000,
		RAMBase:   0x20000000,
		RAMSize:   8 * 1024,
		OBKind:    OBKindNone,
	}

	_ = c.Halt(ctx)

	if cpuid, ok := c.readMem32Safe(ctx, RegCPUID); ok && cpuid != 0 {
		info.CPUID = cpuid
		partNo := (cpuid >> 4) & 0xFFF
		switch partNo {
		case 0xC20:
			info.CoreName = "Cortex-M0"
		case 0xC60:
			info.CoreName = "Cortex-M0+"
		case 0xC23:
			info.CoreName = "Cortex-M3"
		case 0xC24:
			info.CoreName = "Cortex-M4"
		case 0xC27:
			info.CoreName = "Cortex-M7"
		case 0xD20:
			info.CoreName = "Cortex-M23"
		case 0xD21:
			info.CoreName = "Cortex-M33"
		default:
			info.CoreName = fmt.Sprintf("ARM Core (0x%03X)", partNo)
		}
	} else {
		switch info.DPIDR & 0x0FFFFFFF {
		case 0x0BC11477:
			info.CoreName = "Cortex-M0+"
		case 0x0BC01477, 0x0BB11477:
			info.CoreName = "Cortex-M0"
		case 0x0BA01477, 0x0BA04477:
			info.CoreName = "Cortex-M3/M4"
		case 0x0BA02477:
			info.CoreName = "Cortex-M7"
		case 0x0BE12477, 0x0BE02477:
			info.CoreName = "Cortex-M33/M23"
		default:
			info.CoreName = "ARM Debug Port"
		}
	}

	// 1. Check STM32 DBGMCU registers (M3/M4/M7 @ 0xE0042000, M33 @ 0xE0044000, H7 @ 0x5C001000, M0/M0+ @ 0x40015800).
	dbgM3, okM3 := c.readMem32Safe(ctx, 0xE0042000)   // Cortex-M3/M4/M7/L0 DBGMCU_IDCODE
	dbgM33, okM33 := c.readMem32Safe(ctx, 0xE0044000) // Cortex-M33 STM32U5/L5/H5 DBGMCU_IDCODE
	dbgH7, okH7 := c.readMem32Safe(ctx, 0x5C001000)   // STM32H7 DBGMCU_IDC
	dbgM0, okM0 := c.readMem32Safe(ctx, 0x40015800)   // STM32F0/G0/C0/L0/PY32 DBGMCU_IDCODE

	validID := func(v uint32, ok bool) bool {
		return ok && v != 0 && v != 0xFFFFFFFF && (v&0xFFF) != 0 && (v&0xFFF) != 0xFFF
	}
	isM33DevID := func(v uint32) bool {
		switch v & 0xFFF {
		case 0x455, 0x472, 0x476, 0x481, 0x482:
			return true
		}
		return false
	}

	switch {
	case validID(dbgM33, okM33) && isM33DevID(dbgM33):
		classifySTM32(&info, dbgM33)
	case validID(dbgH7, okH7) && ((dbgH7&0xFFF) == 0x450 || (dbgH7&0xFFF) == 0x480 || (dbgH7&0xFFF) == 0x483):
		classifySTM32(&info, dbgH7)
	case validID(dbgM3, okM3):
		classifySTM32(&info, dbgM3)
	case validID(dbgM0, okM0):
		classifySTM32(&info, dbgM0)
	case okM0 && dbgM0 != 0 && dbgM0 != 0xFFFFFFFF && (dbgM0&0xFFF) == 0x000 && (dbgM0>>16) != 0:
		// Puya PY32F0xx (PY32F002A/F003/F030) reports DEV_ID=0x000 with non-zero REV_ID at 0x40015800.
		classifySTM32(&info, dbgM0)
	default:
		// Check WHXY CW32, MindMotion MM32 (0x40007080 / 0x40013400), HDSC HC32L110, or Nordic nRF52 (0x10000100)
		if c.detectCW32FromOTP(ctx, &info) {
			// Populated by detectCW32FromOTP
		} else if c.detectMM32(ctx, &info) {
			// Populated by detectMM32
		} else if c.detectHC32(ctx, &info) {
			// Populated by detectHC32
		} else if cw, ok := c.readMem32Safe(ctx, 0x40010000); ok && (cw&0xFFFF == 0x0030 || cw&0xFFFF == 0x0031 || cw&0xFFFF == 0x0036) {
			info.Vendor = "WHXY (武汉芯源)"
			info.Family = "CW32F0"
			info.DevID = uint16(cw & 0xFFFF)
			info.Name = fmt.Sprintf("CW32F%03X", info.DevID)
			info.FlashBase = 0x00000000
			info.FlashSizeKB = 64
			info.RAMBase = 0x20000000
			info.RAMSize = 8 * 1024
			info.OBKind = OBKindCW32
			info.AlgoKeywords = []string{info.Name, "CW32F030", "CW32"}
		} else if nrfPart, ok := c.readMem32Safe(ctx, 0x10000100); ok && (nrfPart>>16) == 0x0005 {
			info.Vendor = "Nordic"
			info.Family = "nRF52"
			info.DevID = uint16(nrfPart & 0xFFFF)
			info.Name = fmt.Sprintf("nRF%X", nrfPart)
			info.FlashBase = 0x00000000
			info.RAMBase = 0x20000000
			info.RAMSize = 32 * 1024
			info.OBKind = OBKindNRF52
			info.AlgoKeywords = []string{"nrf52", "Nordic"}
		} else if present, locked, err := c.NRF52CtrlAPStatus(ctx); err == nil && present && locked {
			// APPROTECT blocks FICR too, so only the CTRL-AP identifies a locked part.
			info.Vendor = "Nordic"
			info.Family = "nRF52"
			info.Name = "nRF52 (APPROTECT 已锁定)"
			info.FlashBase = 0x00000000
			info.RAMBase = 0x20000000
			info.RAMSize = 24 * 1024
			info.OBKind = OBKindNRF52
			info.AlgoKeywords = []string{"nrf52", "Nordic"}
		}
	}

	// Best-effort Flash size reading when not Read-Protected:
	if info.FlashSizeKB == 0 {
		switch info.OBKind {
		case OBKindSTM32F1, OBKindAT32, OBKindMM32, OBKindHK32:
			if sz, ok := c.readMem16Safe(ctx, 0x1FFFF7E0); ok && sz > 0 && sz <= 4096 {
				info.FlashSizeKB = uint32(sz)
			} else if sz0, ok := c.readMem16Safe(ctx, 0x1FFFF7CC); ok && sz0 > 0 && sz0 <= 512 {
				info.FlashSizeKB = uint32(sz0)
			}
		case OBKindSTM32F4:
			addr := uint32(0x1FFF7A22)
			switch info.DevID {
			case 0x449, 0x451:
				addr = 0x1FF0F442
			case 0x452:
				addr = 0x1FF07A22
			}
			if sz, ok := c.readMem16Safe(ctx, addr); ok && sz > 0 && sz <= 4096 {
				info.FlashSizeKB = uint32(sz)
			}
		case OBKindSTM32G0, OBKindSTM32G4, OBKindSTM32WL:
			addr := uint32(0x1FFF75E0)
			if info.Family == "STM32C0" {
				addr = 0x1FFF75A0
			}
			if sz, ok := c.readMem16Safe(ctx, addr); ok && sz > 0 && sz <= 2048 {
				info.FlashSizeKB = uint32(sz)
			}
		case OBKindSTM32L0:
			if sz, ok := c.readMem16Safe(ctx, 0x1FF8007C); ok && sz > 0 && sz <= 512 {
				info.FlashSizeKB = uint32(sz)
			}
		case OBKindSTM32U5:
			addr := uint32(0x0BFA07A0)
			if info.DevID == 0x472 { // STM32L5
				addr = 0x0BFA05E0
			}
			if sz, ok := c.readMem16Safe(ctx, addr); ok && sz > 0 && sz <= 8192 {
				info.FlashSizeKB = uint32(sz)
			}
		case OBKindSTM32H7:
			addr := uint32(0x1FF1E880)
			if info.DevID == 0x480 {
				addr = 0x08FFF80C
			}
			if sz, ok := c.readMem16Safe(ctx, addr); ok && sz > 0 && sz <= 4096 {
				info.FlashSizeKB = uint32(sz)
			}
		}
	}

	return info, nil
}

// detectCW32FromOTP checks WHXY CW32 Cortex-M0+ factory OTP part signature at 0x001007E0..0x001007E7
// (e.g. "CW32L012", "CW32L011", "CW32L010", "CW32L031", "CW32L083", "CW32F030"), and falls back to
// unlocked SYSCTRL/FLASH peripheral registers when OTP readback is blocked by CW32 RDP Level 1.
func (c *Client) detectCW32FromOTP(ctx context.Context, info *TargetChipInfo) bool {
	if !strings.Contains(info.CoreName, "M0") {
		return false
	}
	w0, ok0 := c.readMem32Safe(ctx, 0x001007E0)
	if !ok0 || w0 != 0x32335743 { // "CW32" in little-endian
		// When CW32L01x has Read Protection (Level 1) active, reading Flash/OTP (0x00000000 / 0x001007E0)
		// is blocked, while SYSCTRL (0x40004000), ISP (0x40004300), and CW_FLASH (0x40022000) remain accessible.
		_, flashReadable := c.readMem32Safe(ctx, 0x00000000)
		sysISR, okISR := c.readMem32Safe(ctx, 0x40004010)   // CW_SYSCTRL->ISR (HSISTABLE=bit0)
		ahben, okAHB := c.readMem32Safe(ctx, 0x40004030)    // CW_SYSCTRL->AHBEN
		ispCfg, okISP := c.readMem32Safe(ctx, 0x40004304)   // CW32L01x factory density word
		if okISR && okAHB && okISP && (sysISR&0xFFFF0000) == 0 && (sysISR&0x3F) != 0 && (ahben&0xFFFF0000) == 0 {
			_ = c.WriteMem32(ctx, 0x40004030, 0x5A5A0000|(ahben&0xFFFF)|(1<<1))
			if cr1, okCR1 := c.readMem32Safe(ctx, 0x40022000); okCR1 && (cr1&0xFFFF0000) == 0 && (((cr1>>5)&0x03) != 0 || !flashReadable) {
				flashKB := uint32(64)
				if ispCfg != 0 && ispCfg != 0xFFFFFFFF && ((ispCfg>>6)&1) == 0 {
					flashKB = 32
				}
				info.Vendor = "WHXY (武汉芯源)"
				info.Family = "CW32L0"
				info.Name = "CW32L012 / L011 (读保护已开启)"
				info.FlashBase = 0x00000000
				info.FlashSizeKB = flashKB
				info.RAMBase = 0x20000000
				info.RAMSize = 6 * 1024
				info.OBKind = OBKindCW32
				info.AlgoKeywords = []string{"CW32L012", "CW32L011", "CW32L010", "CW32"}
				return true
			}
		}
		return false
	}
	w1, ok1 := c.readMem32Safe(ctx, 0x001007E4)
	if !ok1 || w1 == 0 || w1 == 0xFFFFFFFF {
		return false
	}
	var tail [4]byte
	binary.LittleEndian.PutUint32(tail[:], w1)
	var clean []byte
	for _, b := range tail {
		if b == 0 {
			break
		}
		if (b >= '0' && b <= '9') || (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') {
			clean = append(clean, b)
		} else {
			return false
		}
	}
	if len(clean) < 3 {
		return false
	}
	suffix := strings.ToUpper(string(clean)) // e.g. "L012", "L011", "L010", "F030", "L083"
	partName := "CW32" + suffix
	fam := "CW32" + suffix[:2]

	flashKB := uint32(64)
	ramBytes := uint32(8 * 1024)
	obKind := OBKindNone
	switch suffix {
	case "L010":
		flashKB, ramBytes, obKind = 64, 4*1024, OBKindCW32
	case "L011":
		flashKB, ramBytes, obKind = 64, 6*1024, OBKindCW32
	case "L012":
		flashKB, ramBytes, obKind = 64, 8*1024, OBKindCW32
		// On CW32L012, [0x40004304] bit 6 selects 32KB (0) vs 64KB (1) Flash density.
		if cfg, ok := c.readMem32Safe(ctx, 0x40004304); ok && cfg != 0 && cfg != 0xFFFFFFFF {
			if ((cfg >> 6) & 1) == 0 {
				flashKB = 32
			}
		}
	case "F030":
		flashKB, ramBytes, obKind = 64, 8*1024, OBKindCW32
	case "L083":
		flashKB, ramBytes = 256, 24*1024
	case "L052":
		flashKB, ramBytes = 128, 16*1024
	}

	info.Vendor = "WHXY (武汉芯源)"
	info.Family = fam
	info.Name = partName
	info.FlashBase = 0x00000000
	info.FlashSizeKB = flashKB
	info.RAMBase = 0x20000000
	info.RAMSize = ramBytes
	info.OBKind = obKind
	info.AlgoKeywords = []string{partName, "Flash" + partName, "CW32"}
	return true
}

// detectMM32 checks MindMotion MM32 dedicated DBGMCU IDCODE registers:
//   - Cortex-M3 / STAR-MC1 (MM32F3270 / MM32F5270): 0x40007080
//   - Cortex-M0 (MM32L07x / MM32SPIN05 / MM32SPIN27): 0x40013400
func (c *Client) detectMM32(ctx context.Context, info *TargetChipInfo) bool {
	if !strings.Contains(info.CoreName, "M0") {
		if id, ok := c.readMem32Safe(ctx, 0x40007080); ok && id != 0 && id != 0xFFFFFFFF {
			switch id {
			case 0xCC9AA0E7:
				info.DbgIDCode = id
				info.DevID = uint16(id & 0xFFF)
				info.Vendor = "MindMotion (灵动微电子)"
				info.Family = "MM32F3270"
				info.Name = "MM32F3270 / F3277"
				info.FlashBase = 0x08000000
				info.FlashSizeKB = 512
				info.RAMBase = 0x20000000
				info.RAMSize = 128 * 1024
				info.OBKind = OBKindMM32
				info.AlgoKeywords = []string{"MM32F3270_512", "MM32F3270_256", "MM32F3270"}
				return true
			case 0x4D4D0800:
				info.DbgIDCode = id
				info.DevID = uint16(id & 0xFFF)
				info.Vendor = "MindMotion (灵动微电子)"
				info.Family = "MM32F5270"
				info.Name = "MM32F5270"
				info.FlashBase = 0x08000000
				info.FlashSizeKB = 256
				info.RAMBase = 0x20000000
				info.RAMSize = 32 * 1024
				info.OBKind = OBKindMM32
				info.AlgoKeywords = []string{"MM32F5270", "MM32"}
				return true
			}
		}
		return false
	}

	if id, ok := c.readMem32Safe(ctx, 0x40013400); ok && id != 0 && id != 0xFFFFFFFF {
		switch id {
		case 0xCC568091:
			info.DbgIDCode = id
			info.DevID = uint16(id & 0xFFF)
			info.Vendor = "MindMotion (灵动微电子)"
			info.Family = "MM32L0"
			info.Name = "MM32L07x"
			info.FlashBase = 0x08000000
			info.FlashSizeKB = 128
			info.RAMBase = 0x20000000
			info.RAMSize = 8 * 1024
			info.OBKind = OBKindMM32
			info.AlgoKeywords = []string{"MM32L0xx", "MM32L0"}
			return true
		case 0xCC4460B1:
			info.DbgIDCode = id
			info.DevID = uint16(id & 0xFFF)
			info.Vendor = "MindMotion (灵动微电子)"
			info.Family = "MM32SPIN"
			info.Name = "MM32SPIN05"
			info.FlashBase = 0x08000000
			info.FlashSizeKB = 32
			info.RAMBase = 0x20000000
			info.RAMSize = 4 * 1024
			info.OBKind = OBKindMM32
			info.AlgoKeywords = []string{"MM32SPIN05_32", "MM32SPIN05", "MM32SPIN"}
			return true
		case 0xCC56A097:
			info.DbgIDCode = id
			info.DevID = uint16(id & 0xFFF)
			info.Vendor = "MindMotion (灵动微电子)"
			info.Family = "MM32SPIN"
			info.Name = "MM32SPIN27"
			info.FlashBase = 0x08000000
			info.FlashSizeKB = 128
			info.RAMBase = 0x20000000
			info.RAMSize = 12 * 1024
			info.OBKind = OBKindMM32
			info.AlgoKeywords = []string{"MM32SPIN27", "MM32SPIN"}
			return true
		}
	}
	return false
}

// detectHC32 identifies HDSC/XHSC HC32L110 Cortex-M0+ targets via their factory Flash size word at 0x00100C70
// and M0P_FLASH controller presence at 0x40020000.
func (c *Client) detectHC32(ctx context.Context, info *TargetChipInfo) bool {
	if !strings.Contains(info.CoreName, "M0") {
		return false
	}
	szBytes, ok := c.readMem32Safe(ctx, 0x00100C70)
	if !ok || (szBytes != 16384 && szBytes != 32768) {
		return false
	}
	// Verify M0P_FLASH->CR @ 0x40020020 is readable and reserved upper bits are clear.
	if cr, okCR := c.readMem32Safe(ctx, 0x40020020); !okCR || (cr&0xFFFFFC00) != 0 {
		return false
	}
	ramBytes := uint32(2 * 1024)
	if szBytes == 32768 {
		ramBytes = 4 * 1024
	}
	info.Vendor = "HDSC / XHSC (小华/华大)"
	info.Family = "HC32L110"
	info.Name = "HC32L110"
	info.FlashBase = 0x00000000
	info.FlashSizeKB = szBytes / 1024
	info.RAMBase = 0x20000000
	info.RAMSize = ramBytes
	info.OBKind = OBKindHC32M0
	info.AlgoKeywords = []string{"HC32L110", "FlashHC32L110"}
	return true
}

func classifyAT32(info *TargetChipInfo, dbg uint32) bool {
	top12 := dbg >> 20
	nib16 := (dbg >> 16) & 0xF
	is700 := top12 == 0x700 && (nib16 == 0x3 || nib16 == 0x4 || nib16 == 0x5 || nib16 == 0x8 || nib16 == 0xA)
	is500 := top12 == 0x500 && (nib16 == 0x1 || nib16 == 0x2 || nib16 == 0x9)
	if !is700 && !is500 {
		return false
	}

	info.DbgIDCode = dbg
	info.DevID = uint16(dbg & 0xFFF)
	info.RevID = uint16((dbg >> 16) & 0xFFFF)
	info.Vendor = "Artery (雅特力)"
	info.OBKind = OBKindAT32
	info.FlashBase = 0x08000000

	seriesPrefix := dbg & 0xFFFFF000
	switch {
	case top12 == 0x700 && nib16 == 0x8:
		info.Family = "AT32F435"
		info.Name = fmt.Sprintf("AT32F435 / AT32F437 (0x%08X)", dbg)
		info.RAMSize = 128 * 1024
		info.AlgoKeywords = []string{"AT32F435", "AT32F437", "AT32F43x"}
	case top12 == 0x700 && nib16 == 0xA, seriesPrefix == 0x70032000:
		info.Family = "AT32F423"
		info.Name = fmt.Sprintf("AT32F423 (0x%08X)", dbg)
		info.RAMSize = 48 * 1024
		info.AlgoKeywords = []string{"AT32F423", "AT32F4"}
	case seriesPrefix == 0x70053000 || seriesPrefix == 0x70042000:
		info.Family = "AT32F405"
		info.Name = fmt.Sprintf("AT32F402 / AT32F405 (0x%08X)", dbg)
		info.RAMSize = 96 * 1024
		info.AlgoKeywords = []string{"AT32F405", "AT32F402", "AT32F4"}
	case top12 == 0x700 && nib16 == 0x5:
		info.Family = "AT32F403A"
		info.Name = fmt.Sprintf("AT32F403A / AT32F407 (0x%08X)", dbg)
		info.RAMSize = 96 * 1024
		info.AlgoKeywords = []string{"AT32F403A", "AT32F407", "AT32F403", "AT32F4"}
	case dbg == 0x70030250:
		info.Family = "AT32WB415"
		info.Name = "AT32WB415 (0x70030250)"
		info.RAMSize = 32 * 1024
		info.AlgoKeywords = []string{"AT32WB415", "AT32F415"}
	case top12 == 0x700 && nib16 == 0x3:
		info.Family = "AT32F413"
		info.Name = fmt.Sprintf("AT32F413 / AT32F415 (0x%08X)", dbg)
		info.RAMSize = 32 * 1024
		info.AlgoKeywords = []string{"AT32F413", "AT32F415", "AT32F4"}
	case top12 == 0x500 && (nib16 == 0x1 || nib16 == 0x2):
		info.Family = "AT32F421"
		info.Name = fmt.Sprintf("AT32F421 (0x%08X)", dbg)
		info.RAMSize = 16 * 1024
		info.AlgoKeywords = []string{"AT32F421", "AT32F4"}
	case top12 == 0x500 && nib16 == 0x9:
		info.Family = "AT32F425"
		info.Name = fmt.Sprintf("AT32F425 (0x%08X)", dbg)
		info.RAMSize = 20 * 1024
		info.AlgoKeywords = []string{"AT32F425", "AT32F4"}
	default:
		info.Family = "AT32F4"
		info.Name = fmt.Sprintf("AT32 (0x%08X)", dbg)
		info.RAMSize = 64 * 1024
		info.AlgoKeywords = []string{"AT32F4", "AT32"}
	}
	return true
}

// classifyN32 identifies Nationstech / NSING N32 Cortex-M4 chips from DBG->ID at 0xE0042000.
// Unlike STM32 (where bits [15:12] are always 0), N32 encodes DevNum as ((id&0x00F00000)>>20)|((id&0xFF00)>>4)
// so bits [15:12] == 0x4 for N32G45x (0x45x), N32G43x (0x43x), N32G430 (0x430), and N32L40x (0x40x).
func classifyN32(info *TargetChipInfo, dbg uint32) bool {
	if (dbg & 0xF000) != 0x4000 {
		return false
	}
	hi := (dbg >> 8) & 0xFF
	if hi != 0x45 && hi != 0x43 && hi != 0x40 {
		return false
	}
	flashBlocks := (dbg >> 16) & 0x0F // 64KB units on N32G45x/G43x/L40x
	if flashBlocks == 0 || flashBlocks > 8 {
		return false
	}
	devNum := uint16(((dbg & 0x00F00000) >> 20) | ((dbg & 0xFF00) >> 4))
	sramKB := (((dbg >> 28) & 0x0F) + 1) * 16

	info.DbgIDCode = dbg
	info.DevID = devNum
	info.RevID = uint16(dbg & 0xFF)
	info.Vendor = "Nationstech / NSING (国民技术)"
	info.OBKind = OBKindN32
	info.FlashBase = 0x08000000
	info.FlashSizeKB = flashBlocks * 64
	info.RAMBase = 0x20000000
	info.RAMSize = sramKB * 1024

	switch {
	case hi == 0x45:
		info.Family = "N32G45x"
		info.Name = fmt.Sprintf("N32G%03X (N32G45x)", devNum)
		info.AlgoKeywords = []string{"N32G45x", "N32G45"}
	case devNum == 0x430:
		info.Family = "N32G430"
		info.Name = "N32G430"
		info.AlgoKeywords = []string{"N32G430"}
	case hi == 0x43:
		info.Family = "N32G43x"
		info.Name = fmt.Sprintf("N32G%03X (N32G43x)", devNum)
		info.AlgoKeywords = []string{"N32G43x", "N32G43"}
	default: // hi == 0x40
		info.Family = "N32L40x"
		info.Name = fmt.Sprintf("N32L%03X (N32L40x)", devNum)
		info.AlgoKeywords = []string{"N32L40x", "N32L40"}
	}
	return true
}

func classifySTM32(info *TargetChipInfo, dbg uint32) {
	// Check Artery AT32 and Nationstech N32 BEFORE STM32 DEV_ID switch so distinct 32-bit DBG ID formats never collide.
	if classifyAT32(info, dbg) {
		return
	}
	if classifyN32(info, dbg) {
		return
	}

	info.DbgIDCode = dbg
	dev := uint16(dbg & 0xFFF)
	rev := uint16((dbg >> 16) & 0xFFFF)
	info.DevID = dev
	info.RevID = rev
	info.Vendor = "STMicroelectronics"

	switch dev {
	// --- STM32F0 ---
	case 0x444:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F0", "STM32F030 / F031 (x4/x6)", 4*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F0xx", "STM32F0"}
	case 0x440:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F0", "STM32F030x8 / F051", 8*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F0xx_64", "STM32F0xx"}
	case 0x445:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F0", "STM32F04x", 6*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F0xx", "STM32F0"}
	case 0x448:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F0", "STM32F070 / F072", 16*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F0xx_128", "STM32F0xx"}
	case 0x442:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F0", "STM32F030xC / F091", 32*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F0xx_256", "STM32F0xx"}

	// --- PY32F0xx ---
	case 0x000, 0x600:
		info.Vendor, info.Family, info.Name, info.RAMSize, info.OBKind = "Puya (普冉)", "PY32F0", "PY32F002A/F003/F030", 4*1024, OBKindPY32F0
		info.AlgoKeywords = []string{"PY32F0xx", "PY32"}

	// --- STM32G0 & STM32C0 ---
	case 0x443, 0x453, 0x44C, 0x493, 0x44D:
		info.Family, info.OBKind = "STM32C0", OBKindSTM32G0
		switch dev {
		case 0x443:
			info.Name, info.RAMSize = "STM32C011", 6*1024
			info.AlgoKeywords = []string{"STM32C0x_32", "STM32C0x"}
		case 0x453:
			info.Name, info.RAMSize = "STM32C031", 12*1024
			info.AlgoKeywords = []string{"STM32C0x_32", "STM32C0x"}
		case 0x44C:
			info.Name, info.RAMSize = "STM32C051", 12*1024
			info.AlgoKeywords = []string{"STM32C0x_64", "STM32C0x"}
		case 0x493:
			info.Name, info.RAMSize = "STM32C071", 24*1024
			info.AlgoKeywords = []string{"STM32C0x_128", "STM32C0x"}
		default:
			info.Name, info.RAMSize = "STM32C091 / C092", 30*1024
			info.AlgoKeywords = []string{"STM32C0x_256", "STM32C0x"}
		}
	case 0x466:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G0", "STM32G030 / G031 / G041", 8*1024, OBKindSTM32G0
		info.AlgoKeywords = []string{"STM32G0x_64", "STM32G0xx"}

	// --- STM32L0 ---
	case 0x457:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32L0", "STM32L010 / L011 / L021", 2*1024, OBKindSTM32L0
		info.AlgoKeywords = []string{"STM32L0xx_16", "STM32L0xx"}
	case 0x425:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32L0", "STM32L031 / L041", 8*1024, OBKindSTM32L0
		info.AlgoKeywords = []string{"STM32L0xx_32", "STM32L0xx"}
	case 0x417:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32L0", "STM32L051 / L052 / L053 / L063", 8*1024, OBKindSTM32L0
		info.AlgoKeywords = []string{"STM32L0xx_64", "STM32L0xx"}
	case 0x447:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32L0", "STM32L071 / L072 / L073 / L083", 20*1024, OBKindSTM32L0
		info.AlgoKeywords = []string{"STM32L0xx_192", "STM32L0xx_128", "STM32L0xx"}
	case 0x456:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G0", "STM32G050 / G051 / G061", 18*1024, OBKindSTM32G0
		info.AlgoKeywords = []string{"STM32G0xx"}
	case 0x460:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G0", "STM32G070 / G071 / G081", 36*1024, OBKindSTM32G0
		info.AlgoKeywords = []string{"STM32G0x_128", "STM32G0xx"}
	case 0x467:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G0", "STM32G0B0 / G0B1 / G0C1", 128*1024, OBKindSTM32G0
		info.AlgoKeywords = []string{"STM32G0Bx", "STM32G0xx"}

	// --- STM32F1 & GD32F10x / APM32F103 / CH32F103 ---
	case 0x412:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F1", "STM32F103 (Low-density)", 10*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F10x_32", "STM32F10x"}
	case 0x410:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F1", "STM32F103 (Medium-density)", 20*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F10x_128", "STM32F10x"}
		switch rev {
		case 0x1303, 0x2303:
			info.Vendor, info.Family, info.Name = "GigaDevice (兆易创新)", "GD32F10x", "GD32F103 (MD)"
			info.AlgoKeywords = []string{"GD32F10x_MD", "STM32F10x_128"}
		case 0x2000:
			info.Vendor, info.Family, info.Name = "WCH (沁恒)", "CH32F103", "CH32F103"
			info.AlgoKeywords = []string{"CH32F10x", "STM32F10x_128"}
		case 0x3000, 0x1000:
			info.Vendor, info.Family, info.Name = "Geehy (极海)", "APM32F10x", "APM32F103"
			info.AlgoKeywords = []string{"APM32F10x_128", "STM32F10x_128"}
		}
	case 0x414:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F1", "STM32F103 (High-density)", 48*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F10x_512", "STM32F10x"}
	case 0x418:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F1", "STM32F105 / F107", 64*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"STM32F10x_CL", "STM32F10x"}
	case 0x430:
		info.Vendor, info.Family, info.Name, info.RAMSize, info.OBKind = "GigaDevice (兆易创新)", "GD32F30x", "GD32F303 (HD)", 48*1024, OBKindSTM32F1
		info.AlgoKeywords = []string{"GD32F30x_HD", "GD32F30x"}

	// --- STM32F3 ---
	case 0x422, 0x432, 0x438, 0x439, 0x446:
		info.Family, info.RAMSize, info.OBKind = "STM32F3", 32*1024, OBKindSTM32F1
		info.Name = map[uint16]string{
			0x422: "STM32F302 / F303 (xB/xC)", 0x432: "STM32F373", 0x438: "STM32F303 (x6/x8) / F334",
			0x439: "STM32F301 / F302 (x6/x8)", 0x446: "STM32F303 (xD/xE)",
		}[dev]
		info.AlgoKeywords = []string{"STM32F3xx"}

	// --- STM32F2 / STM32F4 / STM32F7 ---
	case 0x411:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F2", "STM32F205 / F207", 64*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F2xx"}
	case 0x413:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F4", "STM32F405 / F407 / F415 / F417", 128*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F4xx_1024", "STM32F4xx_512", "STM32F4xx"}
	case 0x419:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F4", "STM32F427 / F429 / F437 / F439", 192*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F4xx_2048", "STM32F4xx"}
	case 0x423, 0x433:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F4", "STM32F401", 64*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F4xx_256", "STM32F4xx_512", "STM32F4xx"}
	case 0x431:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F4", "STM32F411", 128*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F4xx_512", "STM32F4xx"}
	case 0x421, 0x441, 0x434, 0x463:
		info.Family, info.RAMSize, info.OBKind = "STM32F4", 128*1024, OBKindSTM32F4
		info.Name = map[uint16]string{
			0x421: "STM32F446", 0x441: "STM32F412", 0x434: "STM32F469 / F479", 0x463: "STM32F413 / F423",
		}[dev]
		info.AlgoKeywords = []string{"STM32F4xx"}
	case 0x449:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F7", "STM32F746 / F756 (0x449)", 128*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F7x_"}
	case 0x451:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F7", "STM32F767 / F769 / F777 (0x451)", 128*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F7x_"}
	case 0x452:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32F7", "STM32F722 / F723 / F732 (0x452)", 128*1024, OBKindSTM32F4
		info.AlgoKeywords = []string{"STM32F7x2"}

	// --- STM32G4 / STM32L4 ---
	case 0x468:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G4", "STM32G431 / G441", 32*1024, OBKindSTM32G4
		info.AlgoKeywords = []string{"STM32G4xx_128", "STM32G4xx"}
	case 0x469:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G4", "STM32G473 / G474 / G484", 128*1024, OBKindSTM32G4
		info.AlgoKeywords = []string{"STM32G4xx_512", "STM32G4xx"}
	case 0x479:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32G4", "STM32G491 / G4A1", 112*1024, OBKindSTM32G4
		info.AlgoKeywords = []string{"STM32G4xx_512", "STM32G4xx"}
	case 0x415, 0x435, 0x461, 0x462, 0x464, 0x470, 0x471:
		info.Family, info.RAMSize, info.OBKind = "STM32L4", 64*1024, OBKindSTM32G4
		info.Name = map[uint16]string{
			0x415: "STM32L475 / L476 / L486", 0x435: "STM32L431 / L432 / L433", 0x461: "STM32L496 / L4A6",
			0x462: "STM32L451 / L452", 0x464: "STM32L412 / L422", 0x470: "STM32L4R / L4S", 0x471: "STM32L4P / L4Q",
		}[dev]
		switch dev {
		case 0x470:
			info.AlgoKeywords = []string{"STM32L4Rx"}
		case 0x471:
			info.AlgoKeywords = []string{"STM32L4P"}
		default:
			info.AlgoKeywords = []string{"STM32L4xx"}
		}

	// --- STM32WL / STM32WB (FLASH_BASE @ 0x58004000) ---
	case 0x497:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32WL", "STM32WLE5 / WL55", 64*1024, OBKindSTM32WL
		info.AlgoKeywords = []string{"STM32WLExx_256", "STM32WLxx_CM4", "STM32WL"}
	case 0x495:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32WB", "STM32WB55 / WB50", 192*1024, OBKindSTM32WL
		info.AlgoKeywords = []string{"STM32WB5x_M4_1024", "STM32WB5x_M4_512", "STM32WB"}
	case 0x496:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32WB", "STM32WB35 / WB30", 96*1024, OBKindSTM32WL
		info.AlgoKeywords = []string{"STM32WB3x_M4_512", "STM32WB5x_M4_512", "STM32WB"}
	case 0x494:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32WB", "STM32WB15 / WB10", 48*1024, OBKindSTM32WL
		info.AlgoKeywords = []string{"STM32WB1x_320_M4", "STM32WB"}

	// --- STM32L5 / STM32U5 (Cortex-M33, FLASH_BASE_NS @ 0x40022000) ---
	case 0x472:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32L5", "STM32L552 / L562", 192*1024, OBKindSTM32U5
		info.AlgoKeywords = []string{"STM32L5x_512_0800", "STM32L5"}
	case 0x455:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32U5", "STM32U535 / U545", 192*1024, OBKindSTM32U5
		info.AlgoKeywords = []string{"STM32U5xx_512K_0800", "STM32U5"}
	case 0x482:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32U5", "STM32U575 / U585", 192*1024, OBKindSTM32U5
		info.AlgoKeywords = []string{"STM32U5xx_2M_0800", "STM32U5"}
	case 0x481:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32U5", "STM32U595 / U599 / U5A5 / U5A9", 256*1024, OBKindSTM32U5
		info.AlgoKeywords = []string{"STM32U59x_4M_0800", "STM32U59x_2M_0800", "STM32U5"}
	case 0x476:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32U5", "STM32U5F9 / U5G9", 256*1024, OBKindSTM32U5
		info.AlgoKeywords = []string{"STM32U5Fx_4M_0800", "STM32U5"}

	// --- STM32H7 ---
	case 0x450:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32H7", "STM32H743 / H750 / H753", 128*1024, OBKindSTM32H7
		info.RAMBase = 0x20000000 // DTCM RAM on H7
		info.AlgoKeywords = []string{"STM32H7x_2048", "STM32H7x_128k", "STM32H7x"}
	case 0x480:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32H7", "STM32H7A3 / H7B3 / H7B0", 128*1024, OBKindSTM32H7
		info.RAMBase = 0x20000000
		info.AlgoKeywords = []string{"STM32H7A-B3", "STM32H7B0"}
	case 0x483:
		info.Family, info.Name, info.RAMSize, info.OBKind = "STM32H7", "STM32H723 / H733 / H725 / H735 / H730", 128*1024, OBKindSTM32H7
		info.RAMBase = 0x20000000
		info.AlgoKeywords = []string{"STM32H72x-73x", "STM32H730"}

	// --- AGM Micro (ARM Cortex-M4F AGM32PF100 / PF200) ---
	case 0x601:
		info.Vendor, info.Family, info.Name, info.RAMSize, info.OBKind = "AGM Micro (遨格芯)", "AGM32PF", "AGM32PF100", 64*1024, OBKindAGM32
		info.AlgoKeywords = []string{"AGM32PF100", "AGM32"}
	case 0x602:
		info.Vendor, info.Family, info.Name, info.RAMSize, info.OBKind = "AGM Micro (遨格芯)", "AGM32PF", "AGM32PF200", 64*1024, OBKindAGM32
		info.AlgoKeywords = []string{"AGM32PF200", "AGM32"}

	default:
		info.Name = fmt.Sprintf("ARM MCU (DEV_ID=0x%03X)", dev)
	}
}
