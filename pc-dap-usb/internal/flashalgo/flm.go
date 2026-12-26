package flashalgo

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// FlashSector describes a uniform sector block starting at relative Address within the FlashDevice.
type FlashSector struct {
	Size    uint32 `json:"size"`
	Address uint32 `json:"address"` // Relative offset from FlashDeviceInfo.DevAddr
}

// FlashDeviceInfo corresponds to ARM CMSIS-Pack FlashOS.h `struct FlashDevice`.
type FlashDeviceInfo struct {
	Version      uint16        `json:"version"`
	Name         string        `json:"name"`
	DevType      uint16        `json:"devType"` // 1=OnChip, 2=Ext8Bit, 3=Ext16Bit, 4=Ext32Bit, 5=ExtSPI
	DevAddr      uint32        `json:"devAddr"`
	DevSize      uint32        `json:"devSize"`
	PageSize     uint32        `json:"pageSize"`
	ValEmpty     uint8         `json:"valEmpty"`
	TimeoutProg  uint32        `json:"timeoutProgMs"`
	TimeoutErase uint32        `json:"timeoutEraseMs"`
	Sectors      []FlashSector `json:"sectors"`
}

// IsOptionByteAlgo reports whether this FLM targets an Option Byte / User System Data region.
func (d FlashDeviceInfo) IsOptionByteAlgo(fileName string) bool {
	up := strings.ToUpper(fileName + " " + d.Name)
	if strings.Contains(up, "_OPT") || strings.Contains(up, "_OB") ||
		strings.Contains(up, "OPTION") || strings.Contains(up, "_USD") ||
		strings.Contains(up, "_UICR") {
		return true
	}
	if d.DevAddr >= 0x1FF00000 && d.DevAddr < 0x20000000 && d.DevSize <= 0x10000 {
		return true
	}
	return false
}

// SectorAt resolves the starting absolute address and size of the Flash sector containing `absAddr`.
func (d FlashDeviceInfo) SectorAt(absAddr uint32) (sectorStart uint32, sectorSize uint32) {
	sectorSize = d.PageSize
	if sectorSize == 0 {
		sectorSize = 1024
	}
	sectorBase := d.DevAddr
	for _, s := range d.Sectors {
		regionStart := d.DevAddr + s.Address
		if absAddr >= regionStart && s.Size > 0 {
			sectorSize = s.Size
			sectorBase = regionStart
		}
	}
	offset := absAddr - sectorBase
	sectorStart = absAddr - (offset % sectorSize)
	return sectorStart, sectorSize
}

// ParsedFLM holds the ready-to-upload ARM Thumb position-independent code+data image,
// exact RWPI StaticBase offset (for R9), and function offsets from CodeBase.
type ParsedFLM struct {
	Code             []byte `json:"-"` // Loadable RO + RW + zeroed ZI blob
	CodeBase         uint32 `json:"codeBase"`
	CodeSize         uint32 `json:"codeSize"`
	StaticBaseOffset uint32 `json:"staticBaseOffset"` // R9 = ramCodeAddr + StaticBaseOffset
	StackSize        uint32 `json:"stackSize"`

	InitOffset        uint32 `json:"initOffset"`
	HasInit           bool   `json:"hasInit"`
	UnInitOffset      uint32 `json:"unInitOffset"`
	HasUnInit         bool   `json:"hasUnInit"`
	EraseChipOffset   uint32 `json:"eraseChipOffset"`
	HasEraseChip      bool   `json:"hasEraseChip"`
	EraseSectorOffset uint32 `json:"eraseSectorOffset"`
	HasEraseSector    bool   `json:"hasEraseSector"`
	ProgramPageOffset uint32 `json:"programPageOffset"`
	HasProgramPage    bool   `json:"hasProgramPage"`
	VerifyOffset      uint32 `json:"verifyOffset"`
	HasVerify         bool   `json:"hasVerify"`

	Device FlashDeviceInfo `json:"device"`
}

// ParseFLMFile parses a 32-bit ARM Keil/CMSIS-Pack .FLM file from disk.
func ParseFLMFile(path string) (*ParsedFLM, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseFLMBytes(raw)
}

// ParseFLMBytes parses a 32-bit ARM Keil/CMSIS-Pack .FLM ELF image from memory.
func ParseFLMBytes(data []byte) (*ParsedFLM, error) {
	ef, err := elf.NewFile(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("无效的 ELF/FLM 文件: %w", err)
	}
	defer ef.Close()

	if ef.Class != elf.ELFCLASS32 || ef.Machine != elf.EM_ARM {
		return nil, fmt.Errorf("FLM 必须为 32 位 ARM ELF (当前 class=%v machine=%v)", ef.Class, ef.Machine)
	}

	// 1. Collect PT_LOAD segments (including BSS where Memsz > Filesz).
	const maxAlgoSize = 512 * 1024
	codeMin := uint64(0xFFFFFFFF)
	codeMax := uint64(0)
	var rwProgVaddr *uint64

	for _, p := range ef.Progs {
		if p.Type != elf.PT_LOAD || p.Memsz == 0 {
			continue
		}
		if p.Memsz > maxAlgoSize || p.Filesz > p.Memsz || p.Vaddr > 0xFFFFFFFF || p.Vaddr+p.Memsz < p.Vaddr || p.Vaddr+p.Memsz > 0x100000000 {
			return nil, fmt.Errorf("FLM PT_LOAD 段地址或大小非法 (vaddr=0x%X filesz=%d memsz=%d)", p.Vaddr, p.Filesz, p.Memsz)
		}
		if p.Vaddr < codeMin {
			codeMin = p.Vaddr
		}
		if p.Vaddr+p.Memsz > codeMax {
			codeMax = p.Vaddr + p.Memsz
		}
		if (p.Flags&elf.PF_W) != 0 && (p.Flags&elf.PF_X) == 0 && rwProgVaddr == nil {
			v := p.Vaddr
			rwProgVaddr = &v
		}
	}

	// Fallback to SHF_ALLOC sections if an FLM has no program headers.
	useSectionsFallback := false
	if codeMin >= codeMax {
		useSectionsFallback = true
		for _, sec := range ef.Sections {
			if (sec.Flags&elf.SHF_ALLOC) == 0 || sec.Size == 0 {
				continue
			}
			if sec.Size > maxAlgoSize || sec.Addr > 0xFFFFFFFF || sec.Addr+sec.Size < sec.Addr || sec.Addr+sec.Size > 0x100000000 {
				return nil, fmt.Errorf("FLM Section %s 地址或大小非法 (addr=0x%X size=%d)", sec.Name, sec.Addr, sec.Size)
			}
			if sec.Addr < codeMin {
				codeMin = sec.Addr
			}
			if sec.Addr+sec.Size > codeMax {
				codeMax = sec.Addr + sec.Size
			}
		}
	}
	if codeMin >= codeMax {
		return nil, errors.New("FLM 中未找到任何可加载代码段 (PT_LOAD)")
	}
	if codeMax-codeMin > maxAlgoSize {
		return nil, fmt.Errorf("FLM 加载镜像过大 (%d bytes)", codeMax-codeMin)
	}

	// Zero-initialized by default so ZI/BSS (p_memsz - p_filesz) is properly 0x00!
	blobSize := uint32(codeMax - codeMin)
	// Pad up to 4-byte boundary.
	alignedSize := (blobSize + 3) & ^uint32(3)
	blob := make([]byte, alignedSize)

	if !useSectionsFallback {
		for _, p := range ef.Progs {
			if p.Type != elf.PT_LOAD || p.Memsz == 0 || p.Filesz == 0 {
				continue
			}
			if p.Vaddr < codeMin || p.Vaddr-codeMin > uint64(len(blob)) || p.Filesz > uint64(len(blob))-(p.Vaddr-codeMin) {
				return nil, fmt.Errorf("FLM PT_LOAD 段越界 (vaddr=0x%X filesz=%d)", p.Vaddr, p.Filesz)
			}
			off := uint32(p.Vaddr - codeMin)
			b, rerr := io.ReadAll(io.LimitReader(p.Open(), int64(p.Filesz)+1))
			if rerr != nil {
				return nil, fmt.Errorf("读取 FLM PT_LOAD 段失败: %w", rerr)
			}
			if uint64(len(b)) > p.Filesz {
				b = b[:p.Filesz]
			}
			copy(blob[off:], b)
		}
	} else {
		for _, sec := range ef.Sections {
			if (sec.Flags&elf.SHF_ALLOC) == 0 || sec.Size == 0 || sec.Type == elf.SHT_NOBITS {
				continue
			}
			if sec.Addr < codeMin || sec.Addr-codeMin > uint64(len(blob)) || sec.Size > uint64(len(blob))-(sec.Addr-codeMin) {
				return nil, fmt.Errorf("FLM Section %s 越界 (addr=0x%X size=%d)", sec.Name, sec.Addr, sec.Size)
			}
			b, rerr := sec.Data()
			if rerr != nil {
				return nil, fmt.Errorf("读取 FLM Section %s 失败: %w", sec.Name, rerr)
			}
			if uint64(len(b)) > sec.Size {
				b = b[:sec.Size]
			}
			off := uint32(sec.Addr - codeMin)
			copy(blob[off:], b)
		}
	}

	// 2. Determine exact RWPI StaticBase (R9) offset:
	// First check non-executable SHF_ALLOC|SHF_WRITE sections (PrgData / .data / .bss).
	staticBaseOff := alignedSize // safe default after code if no RW/ZI section exists
	foundRW := false
	var lowestRWAddr uint64 = 0xFFFFFFFF
	for _, sec := range ef.Sections {
		if (sec.Flags&(elf.SHF_ALLOC|elf.SHF_WRITE)) == (elf.SHF_ALLOC|elf.SHF_WRITE) &&
			(sec.Flags&elf.SHF_EXECINSTR) == 0 && sec.Size > 0 {
			if sec.Addr >= codeMin && sec.Addr <= codeMax && sec.Addr < lowestRWAddr {
				lowestRWAddr = sec.Addr
				foundRW = true
			}
		}
	}
	if foundRW {
		staticBaseOff = uint32(lowestRWAddr - codeMin)
	} else if rwProgVaddr != nil && *rwProgVaddr >= codeMin && *rwProgVaddr <= codeMax {
		staticBaseOff = uint32(*rwProgVaddr - codeMin)
	}

	// 3. Resolve symbols (Init, UnInit, EraseChip, EraseSector, ProgramPage, Verify, BlankCheck, FlashDevice).
	syms, err := ef.Symbols()
	if err != nil {
		return nil, fmt.Errorf("读取 FLM 符号表失败: %w", err)
	}

	out := &ParsedFLM{
		Code:             blob,
		CodeBase:         uint32(codeMin),
		CodeSize:         alignedSize,
		StaticBaseOffset: staticBaseOff,
		StackSize:        1024, // Generous 1 KiB stack for complex vendor algorithms (e.g. H7/G4/GD32)
	}

	var flashDevAddr *uint32
	for _, s := range syms {
		// Strip ARM Thumb LSB bit (bit 0) for function offset calculation
		cleanAddr := uint32(s.Value) & ^uint32(1)
		if uint64(cleanAddr) < codeMin && s.Name != "FlashDevice" {
			continue
		}
		fnOff := cleanAddr - uint32(codeMin)

		switch s.Name {
		case "Init":
			out.InitOffset, out.HasInit = fnOff, true
		case "UnInit":
			out.UnInitOffset, out.HasUnInit = fnOff, true
		case "EraseChip":
			out.EraseChipOffset, out.HasEraseChip = fnOff, true
		case "EraseSector":
			out.EraseSectorOffset, out.HasEraseSector = fnOff, true
		case "ProgramPage":
			out.ProgramPageOffset, out.HasProgramPage = fnOff, true
		case "Verify":
			out.VerifyOffset, out.HasVerify = fnOff, true
		case "FlashDevice":
			v := uint32(s.Value)
			flashDevAddr = &v
		}
	}

	if !out.HasProgramPage || (!out.HasEraseSector && !out.HasEraseChip) {
		return nil, errors.New("FLM 缺少必需的烧录入口函数 (ProgramPage / EraseSector)")
	}
	if flashDevAddr == nil || uint64(*flashDevAddr) < codeMin || uint64(*flashDevAddr)-codeMin > uint64(len(blob)) {
		return nil, errors.New("FLM 缺少或越界的 FlashDevice 描述结构体符号")
	}

	fdOff := int(uint64(*flashDevAddr) - codeMin)
	devInfo, err := parseFlashDeviceStruct(blob, fdOff)
	if err != nil {
		return nil, err
	}
	out.Device = devInfo

	// 4. Trim trailing host-only DevDscr (FlashDevice descriptor) from the target SRAM upload image.
	// Standard Keil/CMSIS-Pack .FLM files place PrgCode+PrgData in PH[0] (~400B) and DevDscr in a
	// trailing read-only PH[1] (~4.2KB). Stripping trailing DevDscr cuts SRAM footprint & upload traffic
	// by up to 10x and preserves compatibility with small 3KB/4KB-SRAM Cortex-M0+ MCUs.
	runtimeEnd := trimRuntimeCodeEnd(ef, codeMin, codeMax, *flashDevAddr, out)
	if runtimeEnd > codeMin && runtimeEnd < codeMax {
		trimmedSize := (uint32(runtimeEnd-codeMin) + 3) & ^uint32(3)
		if trimmedSize > 0 && trimmedSize < out.CodeSize && int(trimmedSize) <= len(out.Code) {
			out.Code = out.Code[:trimmedSize]
			out.CodeSize = trimmedSize
			if !foundRW && rwProgVaddr == nil {
				out.StaticBaseOffset = trimmedSize
			}
		}
	}
	return out, nil
}

func trimRuntimeCodeEnd(ef *elf.File, codeMin, codeMax uint64, flashDevAddr uint32, parsed *ParsedFLM) uint64 {
	var maxEnd uint64

	// Check allocated sections first: exclude read-only DevDscr section holding FlashDevice.
	hasAllocSec := false
	for _, sec := range ef.Sections {
		if (sec.Flags&elf.SHF_ALLOC) == 0 || sec.Size == 0 {
			continue
		}
		if sec.Addr < codeMin || sec.Addr+sec.Size > codeMax {
			continue
		}
		hasAllocSec = true
		isExecOrWrite := (sec.Flags & (elf.SHF_EXECINSTR | elf.SHF_WRITE)) != 0
		isDevDscr := strings.EqualFold(strings.TrimSpace(sec.Name), "DevDscr") ||
			(!isExecOrWrite && sec.Addr == uint64(flashDevAddr))
		if isDevDscr && !isExecOrWrite {
			continue
		}
		if sec.Addr+sec.Size > maxEnd {
			maxEnd = sec.Addr + sec.Size
		}
	}

	// Fallback if section headers were stripped: check PT_LOAD program headers.
	if !hasAllocSec {
		for _, p := range ef.Progs {
			if p.Type != elf.PT_LOAD || p.Memsz == 0 {
				continue
			}
			isExecOrWrite := (p.Flags & (elf.PF_X | elf.PF_W)) != 0
			if !isExecOrWrite && p.Vaddr == uint64(flashDevAddr) {
				continue
			}
			if p.Vaddr+p.Memsz > maxEnd {
				maxEnd = p.Vaddr + p.Memsz
			}
		}
	}

	// Guarantee maxEnd never truncates any resolved entry point or RWPI StaticBase.
	ensureOff := func(has bool, off uint32) {
		if has && codeMin+uint64(off)+4 > maxEnd {
			maxEnd = codeMin + uint64(off) + 4
		}
	}
	ensureOff(parsed.HasInit, parsed.InitOffset)
	ensureOff(parsed.HasUnInit, parsed.UnInitOffset)
	ensureOff(parsed.HasEraseChip, parsed.EraseChipOffset)
	ensureOff(parsed.HasEraseSector, parsed.EraseSectorOffset)
	ensureOff(parsed.HasProgramPage, parsed.ProgramPageOffset)
	ensureOff(parsed.HasVerify, parsed.VerifyOffset)
	if parsed.StaticBaseOffset < parsed.CodeSize && codeMin+uint64(parsed.StaticBaseOffset) > maxEnd {
		maxEnd = codeMin + uint64(parsed.StaticBaseOffset)
	}
	if maxEnd == 0 || maxEnd > codeMax {
		return codeMax
	}
	return maxEnd
}

func parseFlashDeviceStruct(blob []byte, offset int) (FlashDeviceInfo, error) {
	// FlashDevice header before sectors[]:
	// uint16 Vers (0..2)
	// char   DevName[128] (2..130)
	// uint16 DevType (130..132)
	// uint32 DevAdr (132..136)
	// uint32 szDev (136..140)
	// uint32 szPage (140..144)
	// uint32 Res (144..148)
	// uint8  valEmpty (148) + 3B pad (149..152)
	// uint32 toProg (152..156)
	// uint32 toErase (156..160)
	// FlashSectors sectors[] (8 bytes each: szSector, AddrSector; terminated by 0xFFFFFFFF/0xFFFFFFFF or 0)
	if offset < 0 || offset+160 > len(blob) {
		return FlashDeviceInfo{}, errors.New("FLM FlashDevice 结构体越界")
	}
	p := blob[offset:]
	nameRaw := p[2:130]
	if nul := bytes.IndexByte(nameRaw, 0); nul >= 0 {
		nameRaw = nameRaw[:nul]
	}
	dev := FlashDeviceInfo{
		Version:      binary.LittleEndian.Uint16(p[0:2]),
		Name:         strings.TrimSpace(string(nameRaw)),
		DevType:      binary.LittleEndian.Uint16(p[130:132]),
		DevAddr:      binary.LittleEndian.Uint32(p[132:136]),
		DevSize:      binary.LittleEndian.Uint32(p[136:140]),
		PageSize:     binary.LittleEndian.Uint32(p[140:144]),
		ValEmpty:     p[148],
		TimeoutProg:  binary.LittleEndian.Uint32(p[152:156]),
		TimeoutErase: binary.LittleEndian.Uint32(p[156:160]),
	}
	if dev.PageSize == 0 {
		dev.PageSize = 256
	}
	if dev.PageSize > 1<<20 {
		return FlashDeviceInfo{}, fmt.Errorf("FLM PageSize 异常过大 (%d bytes)", dev.PageSize)
	}
	if dev.TimeoutProg == 0 {
		dev.TimeoutProg = 3000
	}
	if dev.TimeoutErase == 0 {
		dev.TimeoutErase = 8000
	}

	secBytes := p[160:]
	const maxSectors = 512
	for len(secBytes) >= 8 && len(dev.Sectors) < maxSectors {
		sz := binary.LittleEndian.Uint32(secBytes[0:4])
		addr := binary.LittleEndian.Uint32(secBytes[4:8])
		if sz == 0 || sz == 0xFFFFFFFF || addr == 0xFFFFFFFF {
			break
		}
		dev.Sectors = append(dev.Sectors, FlashSector{Size: sz, Address: addr})
		secBytes = secBytes[8:]
	}
	return dev, nil
}
