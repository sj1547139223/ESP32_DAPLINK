package flashalgo

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func makeHexRecord(addr uint16, recType uint8, payload []byte) string {
	raw := []byte{uint8(len(payload)), uint8(addr >> 8), uint8(addr), recType}
	raw = append(raw, payload...)
	var sum uint8
	for _, b := range raw {
		sum += b
	}
	chk := uint8(0) - sum
	raw = append(raw, chk)
	return fmt.Sprintf(":%X\n", raw)
}

func TestParseIntelHexAndMerge(t *testing.T) {
	var sb strings.Builder
	// Extended Linear Address 0x0800
	sb.WriteString(makeHexRecord(0x0000, 0x04, []byte{0x08, 0x00}))
	// Two contiguous 16-byte lines at 0x0000 and 0x0010 -> should merge into 32 bytes at 0x08000000
	d1 := bytes.Repeat([]byte{0x11, 0x22, 0x33, 0x44}, 4)
	d2 := bytes.Repeat([]byte{0xAA, 0xBB, 0xCC, 0xDD}, 4)
	sb.WriteString(makeHexRecord(0x0010, 0x00, d2)) // Out of order intentionally!
	sb.WriteString(makeHexRecord(0x0000, 0x00, d1))
	// Disjoint segment at 0x08001000
	sb.WriteString(makeHexRecord(0x1000, 0x00, []byte{0xDE, 0xAD, 0xBE, 0xEF}))
	// Start Linear Address 0x08000101
	sb.WriteString(makeHexRecord(0x0000, 0x05, []byte{0x08, 0x00, 0x01, 0x01}))
	// EOF
	sb.WriteString(":00000001FF\n")

	img, err := ParseIntelHex(strings.NewReader(sb.String()))
	if err != nil {
		t.Fatalf("ParseIntelHex: %v", err)
	}
	if len(img.Segments) != 2 {
		t.Fatalf("expected 2 merged segments, got %d", len(img.Segments))
	}
	if img.Segments[0].Address != 0x08000000 || len(img.Segments[0].Data) != 32 {
		t.Fatalf("unexpected seg[0]: addr=0x%08X len=%d", img.Segments[0].Address, len(img.Segments[0].Data))
	}
	if !bytes.Equal(img.Segments[0].Data[:16], d1) || !bytes.Equal(img.Segments[0].Data[16:], d2) {
		t.Fatalf("merged segment bytes mismatch")
	}
	if img.Segments[1].Address != 0x08001000 || img.TotalBytes != 36 {
		t.Fatalf("unexpected seg[1] or TotalBytes=%d", img.TotalBytes)
	}
	if img.EntryAddress == nil || *img.EntryAddress != 0x08000101 {
		t.Fatalf("unexpected EntryAddress: %v", img.EntryAddress)
	}
}

// buildSyntheticARMFLM creates a genuine 32-bit ARM ELF (.FLM) with PT_LOAD RO + RW/ZI,
// symbol table (Init, UnInit, EraseChip, EraseSector, ProgramPage, Verify, FlashDevice),
// and FlashDevice descriptor for testing ParseFLMBytes & HTTP Range Pack pulling!
func buildSyntheticARMFLM(devName string, devAddr, devSize, pageSize, sectorSize uint32) []byte {
	// Layout of code+data blob (512 bytes):
	// 0x000..0x01F: Thumb dummy functions (BX LR = 0x4770, MOVS R0, #0 = 0x2000)
	//   0x000: Init        (MOVS R0,#0; BX LR)
	//   0x004: UnInit      (MOVS R0,#0; BX LR)
	//   0x008: EraseChip   (MOVS R0,#0; BX LR)
	//   0x00C: EraseSector (MOVS R0,#0; BX LR)
	//   0x010: ProgramPage (MOVS R0,#0; BX LR)
	//   0x014: Verify      (ADD R0, R0, R1; BX LR -> returns addr+size!)
	// 0x020..0x0DF: FlashDevice struct (160B header + 16B sector table = 176B)
	// 0x100..0x13F: PrgData RW/ZI section (StaticBase expected = 0x100!)
	code := make([]byte, 0x110) // 0x100 RO + 0x10 initialized RW (+ 0x30 BSS in memsz)
	putStub := func(off int) {
		binary.LittleEndian.PutUint16(code[off:], 0x2000)   // MOVS R0, #0
		binary.LittleEndian.PutUint16(code[off+2:], 0x4770) // BX LR
	}
	putStub(0x000)
	putStub(0x004)
	putStub(0x008)
	putStub(0x00C)
	putStub(0x010)
	binary.LittleEndian.PutUint16(code[0x014:], 0x1840) // ADDS R0, R0, R1
	binary.LittleEndian.PutUint16(code[0x016:], 0x4770) // BX LR

	fd := code[0x020:]
	binary.LittleEndian.PutUint16(fd[0:2], 0x0101)
	copy(fd[2:130], []byte(devName))
	binary.LittleEndian.PutUint16(fd[130:132], 1) // OnChip
	binary.LittleEndian.PutUint32(fd[132:136], devAddr)
	binary.LittleEndian.PutUint32(fd[136:140], devSize)
	binary.LittleEndian.PutUint32(fd[140:144], pageSize)
	fd[148] = 0xFF
	binary.LittleEndian.PutUint32(fd[152:156], 500)
	binary.LittleEndian.PutUint32(fd[156:160], 2000)
	binary.LittleEndian.PutUint32(fd[160:164], sectorSize)
	binary.LittleEndian.PutUint32(fd[164:168], 0x00000000)
	binary.LittleEndian.PutUint32(fd[168:172], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(fd[172:176], 0xFFFFFFFF)

	// Build minimal valid 32-bit Little-Endian ARM ELF
	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}
	shstrNull := uint32(0)
	_ = shstrNull
	nPrgCode := addStr("PrgCode")
	nPrgData := addStr("PrgData")
	nSymtab := addStr(".symtab")
	nStrtab := addStr(".strtab")

	type symDef struct {
		name string
		val  uint32
		info uint8
		shnd uint16
	}
	syms := []symDef{
		{"", 0, 0, 0},
		{"Init", 0x000 | 1, 0x12, 1}, // Thumb LSB=1 at offset 0! Tests offset-0 Thumb function edge case!
		{"UnInit", 0x004 | 1, 0x12, 1},
		{"EraseChip", 0x008 | 1, 0x12, 1},
		{"EraseSector", 0x00C | 1, 0x12, 1},
		{"ProgramPage", 0x010 | 1, 0x12, 1},
		{"Verify", 0x014 | 1, 0x12, 1},
		{"FlashDevice", 0x020, 0x11, 1},
	}
	var symBuf bytes.Buffer
	for _, s := range syms {
		var nameOff uint32
		if s.name != "" {
			nameOff = addStr(s.name)
		}
		var ent [16]byte
		binary.LittleEndian.PutUint32(ent[0:4], nameOff)
		binary.LittleEndian.PutUint32(ent[4:8], s.val)
		binary.LittleEndian.PutUint32(ent[8:12], 4)
		ent[12] = s.info
		binary.LittleEndian.PutUint16(ent[14:16], s.shnd)
		symBuf.Write(ent[:])
	}

	// File offsets:
	// 0x000..0x034: Elf32_Ehdr (52B)
	// 0x034..0x074: 2 * Elf32_Phdr (64B)
	// 0x080..0x190: code+rw (0x110B)
	// 0x190..     : symtab
	// after symtab: strtab
	// after strtab (aligned 4): 5 * Elf32_Shdr (5 * 40 = 200B)
	const codeFileOff = 0x80
	symFileOff := codeFileOff + len(code)
	strFileOff := symFileOff + symBuf.Len()
	shdrFileOff := (strFileOff + strtab.Len() + 3) & ^3

	out := make([]byte, shdrFileOff+5*40)
	// Ehdr
	copy(out[0:4], []byte{0x7F, 'E', 'L', 'F'})
	out[4] = 1                                    // ELFCLASS32
	out[5] = 1                                    // ELFDATA2LSB
	out[6] = 1                                    // EV_CURRENT
	binary.LittleEndian.PutUint16(out[16:18], 2)  // ET_EXEC
	binary.LittleEndian.PutUint16(out[18:20], 40) // EM_ARM
	binary.LittleEndian.PutUint32(out[20:24], 1)
	binary.LittleEndian.PutUint32(out[28:32], 52) // e_phoff
	binary.LittleEndian.PutUint32(out[32:36], uint32(shdrFileOff))
	binary.LittleEndian.PutUint16(out[40:42], 52)
	binary.LittleEndian.PutUint16(out[42:44], 32)
	binary.LittleEndian.PutUint16(out[44:46], 2) // 2 PT_LOAD headers
	binary.LittleEndian.PutUint16(out[46:48], 40)
	binary.LittleEndian.PutUint16(out[48:50], 5) // 5 sections
	binary.LittleEndian.PutUint16(out[50:52], 4) // shstrndx = 4 (.strtab)

	// Phdr 0: RO (PF_R|PF_X = 5)
	ph0 := out[52:84]
	binary.LittleEndian.PutUint32(ph0[0:4], 1) // PT_LOAD
	binary.LittleEndian.PutUint32(ph0[4:8], codeFileOff)
	binary.LittleEndian.PutUint32(ph0[8:12], 0x000)
	binary.LittleEndian.PutUint32(ph0[16:20], 0x100)
	binary.LittleEndian.PutUint32(ph0[20:24], 0x100)
	binary.LittleEndian.PutUint32(ph0[24:28], 5)

	// Phdr 1: RW+ZI (PF_R|PF_W = 6), filesz=0x10, memsz=0x40
	ph1 := out[84:116]
	binary.LittleEndian.PutUint32(ph1[0:4], 1) // PT_LOAD
	binary.LittleEndian.PutUint32(ph1[4:8], codeFileOff+0x100)
	binary.LittleEndian.PutUint32(ph1[8:12], 0x100)
	binary.LittleEndian.PutUint32(ph1[16:20], 0x10)
	binary.LittleEndian.PutUint32(ph1[20:24], 0x40)
	binary.LittleEndian.PutUint32(ph1[24:28], 6)

	copy(out[codeFileOff:], code)
	copy(out[symFileOff:], symBuf.Bytes())
	copy(out[strFileOff:], strtab.Bytes())

	putShdr := func(idx int, name, typ, flags, addr, off, sz, link, entsz uint32) {
		s := out[shdrFileOff+idx*40 : shdrFileOff+(idx+1)*40]
		binary.LittleEndian.PutUint32(s[0:4], name)
		binary.LittleEndian.PutUint32(s[4:8], typ)
		binary.LittleEndian.PutUint32(s[8:12], flags)
		binary.LittleEndian.PutUint32(s[12:16], addr)
		binary.LittleEndian.PutUint32(s[16:20], off)
		binary.LittleEndian.PutUint32(s[20:24], sz)
		binary.LittleEndian.PutUint32(s[24:28], link)
		binary.LittleEndian.PutUint32(s[36:40], entsz)
	}
	// 1: PrgCode (SHT_PROGBITS=1, SHF_ALLOC|SHF_EXECINSTR=6)
	putShdr(1, nPrgCode, 1, 6, 0x000, codeFileOff, 0x100, 0, 0)
	// 2: PrgData (SHT_PROGBITS=1, SHF_ALLOC|SHF_WRITE=3)
	putShdr(2, nPrgData, 1, 3, 0x100, codeFileOff+0x100, 0x40, 0, 0)
	// 3: .symtab (SHT_SYMTAB=2, link=4, entsize=16)
	putShdr(3, nSymtab, 2, 0, 0, uint32(symFileOff), uint32(symBuf.Len()), 4, 16)
	// 4: .strtab (SHT_STRTAB=3)
	putShdr(4, nStrtab, 3, 0, 0, uint32(strFileOff), uint32(strtab.Len()), 0, 0)
	return out
}

func buildKeilTwoSegmentFLMWithTrailingDevDscr(devName string, devAddr, devSize, pageSize, sectorSize uint32) []byte {
	// Mirrors Keil MDK FlashCW32L012.FLM:
	// PH[0]: vaddr=0x000, filesz=0x19C, memsz=0x19C, flags=PF_R|PF_W|PF_X (PrgCode 0x188 + PrgData 0x14)
	// PH[1]: vaddr=0x19C, filesz=0x10A0, memsz=0x10A0, flags=PF_R (DevDscr: FlashDevice 4256B)
	const prgLen = 0x19C
	const devLen = 0x10A0
	payload := make([]byte, prgLen+devLen)
	for _, off := range []int{0x008, 0x08A, 0x0A6, 0x0DA, 0x108, 0x13C} {
		binary.LittleEndian.PutUint16(payload[off:], 0x2000)
		binary.LittleEndian.PutUint16(payload[off+2:], 0x4770)
	}
	fd := payload[prgLen:]
	binary.LittleEndian.PutUint16(fd[0:2], 0x0101)
	copy(fd[2:130], []byte(devName))
	binary.LittleEndian.PutUint16(fd[130:132], 1)
	binary.LittleEndian.PutUint32(fd[132:136], devAddr)
	binary.LittleEndian.PutUint32(fd[136:140], devSize)
	binary.LittleEndian.PutUint32(fd[140:144], pageSize)
	fd[148] = 0xFF
	binary.LittleEndian.PutUint32(fd[152:156], 100)
	binary.LittleEndian.PutUint32(fd[156:160], 3000)
	binary.LittleEndian.PutUint32(fd[160:164], sectorSize)
	binary.LittleEndian.PutUint32(fd[164:168], 0)
	binary.LittleEndian.PutUint32(fd[168:172], 0xFFFFFFFF)
	binary.LittleEndian.PutUint32(fd[172:176], 0xFFFFFFFF)

	var strtab bytes.Buffer
	strtab.WriteByte(0)
	addStr := func(s string) uint32 {
		off := uint32(strtab.Len())
		strtab.WriteString(s)
		strtab.WriteByte(0)
		return off
	}
	nPrgCode := addStr("PrgCode")
	nPrgData := addStr("PrgData")
	nDevDscr := addStr("DevDscr")
	nSymtab := addStr(".symtab")
	nStrtab := addStr(".strtab")

	var symBuf bytes.Buffer
	putSym := func(name string, val uint32, info uint8, shnd uint16) {
		var nameOff uint32
		if name != "" {
			nameOff = addStr(name)
		}
		var ent [16]byte
		binary.LittleEndian.PutUint32(ent[0:4], nameOff)
		binary.LittleEndian.PutUint32(ent[4:8], val)
		binary.LittleEndian.PutUint32(ent[8:12], 4)
		ent[12] = info
		binary.LittleEndian.PutUint16(ent[14:16], shnd)
		symBuf.Write(ent[:])
	}
	putSym("", 0, 0, 0)
	putSym("Init", 0x008|1, 0x12, 1)
	putSym("UnInit", 0x08A|1, 0x12, 1)
	putSym("EraseChip", 0x0A6|1, 0x12, 1)
	putSym("EraseSector", 0x0DA|1, 0x12, 1)
	putSym("ProgramPage", 0x108|1, 0x12, 1)
	putSym("Verify", 0x13C|1, 0x12, 1)
	putSym("FlashDevice", prgLen, 0x11, 3)

	const codeFileOff = 0x80
	symFileOff := codeFileOff + len(payload)
	strFileOff := symFileOff + symBuf.Len()
	shdrFileOff := (strFileOff + strtab.Len() + 3) & ^3

	out := make([]byte, shdrFileOff+6*40)
	copy(out[0:4], []byte{0x7F, 'E', 'L', 'F'})
	out[4], out[5], out[6] = 1, 1, 1
	binary.LittleEndian.PutUint16(out[16:18], 2)
	binary.LittleEndian.PutUint16(out[18:20], 40)
	binary.LittleEndian.PutUint32(out[20:24], 1)
	binary.LittleEndian.PutUint32(out[28:32], 52)
	binary.LittleEndian.PutUint32(out[32:36], uint32(shdrFileOff))
	binary.LittleEndian.PutUint16(out[40:42], 52)
	binary.LittleEndian.PutUint16(out[42:44], 32)
	binary.LittleEndian.PutUint16(out[44:46], 2)
	binary.LittleEndian.PutUint16(out[46:48], 40)
	binary.LittleEndian.PutUint16(out[48:50], 6)
	binary.LittleEndian.PutUint16(out[50:52], 5)

	ph0 := out[52:84]
	binary.LittleEndian.PutUint32(ph0[0:4], 1)
	binary.LittleEndian.PutUint32(ph0[4:8], codeFileOff)
	binary.LittleEndian.PutUint32(ph0[8:12], 0)
	binary.LittleEndian.PutUint32(ph0[16:20], prgLen)
	binary.LittleEndian.PutUint32(ph0[20:24], prgLen)
	binary.LittleEndian.PutUint32(ph0[24:28], 7) // PF_R|PF_W|PF_X

	ph1 := out[84:116]
	binary.LittleEndian.PutUint32(ph1[0:4], 1)
	binary.LittleEndian.PutUint32(ph1[4:8], codeFileOff+prgLen)
	binary.LittleEndian.PutUint32(ph1[8:12], prgLen)
	binary.LittleEndian.PutUint32(ph1[16:20], devLen)
	binary.LittleEndian.PutUint32(ph1[20:24], devLen)
	binary.LittleEndian.PutUint32(ph1[24:28], 4) // PF_R only

	copy(out[codeFileOff:], payload)
	copy(out[symFileOff:], symBuf.Bytes())
	copy(out[strFileOff:], strtab.Bytes())

	putShdr := func(idx int, name, typ, flags, addr, off, sz, link, entsz uint32) {
		s := out[shdrFileOff+idx*40 : shdrFileOff+(idx+1)*40]
		binary.LittleEndian.PutUint32(s[0:4], name)
		binary.LittleEndian.PutUint32(s[4:8], typ)
		binary.LittleEndian.PutUint32(s[8:12], flags)
		binary.LittleEndian.PutUint32(s[12:16], addr)
		binary.LittleEndian.PutUint32(s[16:20], off)
		binary.LittleEndian.PutUint32(s[20:24], sz)
		binary.LittleEndian.PutUint32(s[24:28], link)
		binary.LittleEndian.PutUint32(s[36:40], entsz)
	}
	putShdr(1, nPrgCode, 1, 6, 0x000, codeFileOff, 0x188, 0, 0)
	putShdr(2, nPrgData, 1, 3, 0x188, codeFileOff+0x188, 0x14, 0, 0)
	putShdr(3, nDevDscr, 1, 2, prgLen, codeFileOff+prgLen, devLen, 0, 0)
	putShdr(4, nSymtab, 2, 0, 0, uint32(symFileOff), uint32(symBuf.Len()), 5, 16)
	putShdr(5, nStrtab, 3, 0, 0, uint32(strFileOff), uint32(strtab.Len()), 0, 0)
	return out
}

func TestParseFLMAndHTTPRangePackPull(t *testing.T) {
	flmBytes := buildSyntheticARMFLM("STM32F0xx 64KB Flash", 0x08000000, 64*1024, 1024, 1024)
	parsed, err := ParseFLMBytes(flmBytes)
	if err != nil {
		t.Fatalf("ParseFLMBytes: %v", err)
	}
	if !parsed.HasInit || parsed.InitOffset != 0 {
		t.Fatalf("expected Init at offset 0 (Thumb stripped), got has=%v off=0x%X", parsed.HasInit, parsed.InitOffset)
	}
	if parsed.StaticBaseOffset != 0x100 {
		t.Fatalf("expected RWPI StaticBaseOffset=0x100, got 0x%X", parsed.StaticBaseOffset)
	}
	// Verify BSS tail (0x110..0x140) is zero-initialized, NOT 0xFF!
	for i := 0x110; i < 0x140; i++ {
		if parsed.Code[i] != 0x00 {
			t.Fatalf("expected zeroed ZI/BSS at 0x%X, got 0x%02X", i, parsed.Code[i])
		}
	}
	if parsed.Device.Name != "STM32F0xx 64KB Flash" || len(parsed.Device.Sectors) != 1 || parsed.Device.Sectors[0].Size != 1024 {
		t.Fatalf("unexpected FlashDevice: %+v", parsed.Device)
	}

	// Verify trailing read-only DevDscr PT_LOAD segment (like Keil WHXY CW32L012 4256B DevDscr)
	// is parsed on the host but stripped from the target SRAM upload blob!
	flmWithTrailingDevDscr := buildKeilTwoSegmentFLMWithTrailingDevDscr("CW32L012", 0x00000000, 64*1024, 512, 512)
	cwParsed, err := ParseFLMBytes(flmWithTrailingDevDscr)
	if err != nil {
		t.Fatalf("ParseFLMBytes(trailing DevDscr): %v", err)
	}
	if cwParsed.Device.Name != "CW32L012" || cwParsed.Device.PageSize != 512 {
		t.Fatalf("unexpected CW32L012 FlashDevice: %+v", cwParsed.Device)
	}
	if cwParsed.CodeSize != 0x19C {
		t.Fatalf("expected trailing 4256B DevDscr to be trimmed leaving CodeSize=0x19C (412B), got 0x%X (%dB)", cwParsed.CodeSize, cwParsed.CodeSize)
	}
	if cwParsed.StaticBaseOffset != 0x188 {
		t.Fatalf("expected StaticBaseOffset=0x188, got 0x%X", cwParsed.StaticBaseOffset)
	}

	// Build a realistic .pack ZIP archive with a .pdsc + Flash/STM32F0xx_64.FLM + Flash/STM32F0xx_OPT.FLM + dummy 256KB doc
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	wPdsc, _ := zw.Create("Keil.STM32F0xx_DFP.pdsc")
	_, _ = wPdsc.Write([]byte(`<?xml version="1.0"?><package><devices><family Dfamily="STM32F0">
		<algorithm name="Flash/STM32F0xx_64.FLM" start="0x08000000" size="0x10000" RAMstart="0x20000000" RAMsize="0x2000" default="1"/>
		<algorithm name="Flash/STM32F0xx_OPT.FLM" start="0x1FFFF800" size="0x0010" RAMstart="0x20000000" RAMsize="0x1000" default="0"/>
	</family></devices></package>`))
	wFlm1, _ := zw.Create("Flash/STM32F0xx_64.FLM")
	_, _ = wFlm1.Write(flmBytes)
	optFlm := buildSyntheticARMFLM("STM32F0xx Flash Options", 0x1FFFF800, 16, 16, 16)
	wFlm2, _ := zw.Create("Flash/STM32F0xx_OPT.FLM")
	_, _ = wFlm2.Write(optFlm)
	wBig, _ := zw.Create("Docs/huge_manual.bin")
	_, _ = wBig.Write(bytes.Repeat([]byte("DOC"), 90000))
	_ = zw.Close()
	packData := zipBuf.Bytes()

	// Serve via http.ServeContent (supports HTTP 206 Partial Content Range requests!)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "Keil.STM32F0xx_DFP.2.1.1.pack", testZeroTime, bytes.NewReader(packData))
	}))
	defer srv.Close()

	store, err := NewAlgoStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAlgoStore: %v", err)
	}
	pulled, err := store.PullOnline(context.Background(), srv.URL+"/Keil.STM32F0xx_DFP.2.1.1.pack", "", nil)
	if err != nil {
		t.Fatalf("PullOnline via HTTP Range: %v", err)
	}
	if len(pulled) != 2 {
		t.Fatalf("expected 2 pulled FLM algorithms, got %d", len(pulled))
	}
	best := store.MatchBest([]string{"STM32F0xx_64"}, 0x08000000, 16384)
	if best == nil || best.FileName != "STM32F0xx_64.FLM" || best.IsOptionByte {
		t.Fatalf("unexpected MatchBest: %+v", best)
	}
	if best.RAMSize != 0x2000 {
		t.Fatalf("expected pdsc RAMsize=0x2000, got 0x%X", best.RAMSize)
	}
}

func TestEncodeIntelHexRoundTripAndHelpers(t *testing.T) {
	// Test crossing a 64 KiB boundary (0x0800FFF0 .. 0x08010020) and multiple segments!
	seg0Data := make([]byte, 48)
	for i := range seg0Data {
		seg0Data[i] = byte(i + 1)
	}
	seg1Data := []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xDE, 0xAD, 0xBE, 0xEF}
	entry := uint32(0x0800FFF1)
	orig := &FirmwareImage{
		Format:   "ihex",
		FileName: "test.hex",
		Segments: []Segment{
			{Address: 0x0800FFF0, Data: seg0Data, Size: len(seg0Data)},
			{Address: 0x08020000, Data: seg1Data, Size: len(seg1Data)},
		},
		TotalBytes:     len(seg0Data) + len(seg1Data),
		LowestAddress:  0x0800FFF0,
		HighestAddress: 0x08020000 + uint32(len(seg1Data)),
		EntryAddress:   &entry,
	}

	encoded := EncodeIntelHex(orig)
	if !strings.Contains(encoded, ":020000040800F2") || !strings.Contains(encoded, ":020000040801F1") || !strings.Contains(encoded, ":00000001FF") {
		t.Fatalf("encoded Intel HEX missing expected ELA/EOF records:\n%s", encoded)
	}

	parsed, err := ParseIntelHex(strings.NewReader(encoded))
	if err != nil {
		t.Fatalf("ParseIntelHex round-trip failed: %v", err)
	}
	if len(parsed.Segments) != 2 || parsed.CRC32() != orig.CRC32() {
		t.Fatalf("round-trip mismatch: segs=%d crc=0x%08X want=0x%08X", len(parsed.Segments), parsed.CRC32(), orig.CRC32())
	}
	if !bytes.Equal(parsed.Segments[0].Data, seg0Data) || !bytes.Equal(parsed.Segments[1].Data, seg1Data) {
		t.Fatalf("round-trip segment data mismatch")
	}

	// Test FindBytes & NextNonFFOffset
	sIdx, off, found := parsed.FindBytes([]byte{0xDE, 0xAD, 0xBE, 0xEF}, 0, 0)
	if !found || sIdx != 1 || off != 16 {
		t.Fatalf("FindBytes failed: found=%v seg=%d off=%d", found, sIdx, off)
	}
	nonFF, ok := parsed.NextNonFFOffset(1, 0)
	if !ok || nonFF != 16 {
		t.Fatalf("NextNonFFOffset failed: ok=%v off=%d", ok, nonFF)
	}
}

func TestResolveAlgorithmThreeTierPriority(t *testing.T) {
	// Serve a mock STM32F4 .pack over HTTP Range
	f4Flm := buildSyntheticARMFLM("STM32F4xx 1MB Flash", 0x08000000, 1024*1024, 1024, 16384)
	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	wf, _ := zw.Create("Flash/STM32F4xx_1024.FLM")
	_, _ = wf.Write(f4Flm)
	_ = zw.Close()
	packBytes := zipBuf.Bytes()

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.ServeContent(w, r, "Keil.STM32F4xx_DFP.2.17.1.pack", testZeroTime, bytes.NewReader(packBytes))
	}))
	defer srv.Close()

	store, err := NewAlgoStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAlgoStore: %v", err)
	}

	// Tier 2: STM32F103C8 has no local FLM yet, but supports built-in direct driver -> must NOT hit network!
	f1Chip, ok := LookupChip("STM32F103C8")
	if !ok {
		t.Fatal("STM32F103C8 missing from catalog")
	}
	resF1, err := ResolveAlgorithmForChip(context.Background(), store, f1Chip, true, nil)
	if err != nil {
		t.Fatalf("Resolve STM32F103C8: %v", err)
	}
	if resF1.Strategy != "builtin_direct" || resF1.AlgoID != "builtin" || hits != 0 {
		t.Fatalf("expected builtin_direct with 0 network hits, got %+v hits=%d", resF1, hits)
	}

	// Tier 3: STM32F407VG has no local FLM and NO built-in direct -> must pull from online!
	f4Chip, ok := LookupChip("STM32F407VG")
	if !ok {
		t.Fatal("STM32F407VG missing from catalog")
	}
	f4Chip.PackID = srv.URL + "/Keil.STM32F4xx_DFP.2.17.1.pack"
	resF4, err := ResolveAlgorithmForChip(context.Background(), store, f4Chip, true, nil)
	if err != nil {
		t.Fatalf("Resolve STM32F407VG: %v", err)
	}
	if resF4.Strategy != "pulled_flm" || resF4.Algo == nil || resF4.Algo.FileName != "STM32F4xx_1024.FLM" || hits == 0 {
		t.Fatalf("expected pulled_flm, got %+v hits=%d", resF4, hits)
	}

	// Tier 1: Calling again for STM32F407VG must hit local cache with ZERO additional HTTP requests!
	hitsBefore := hits
	resF4Cached, err := ResolveAlgorithmForChip(context.Background(), store, f4Chip, true, nil)
	if err != nil {
		t.Fatalf("Resolve cached STM32F407VG: %v", err)
	}
	if resF4Cached.Strategy != "local_flm" || hits != hitsBefore {
		t.Fatalf("expected local_flm without network calls, got %+v (hits %d -> %d)", resF4Cached, hitsBefore, hits)
	}

	// Ensure STM32F4 FLM does NOT wrongly match STM32F103C8 even though both start at 0x08000000!
	resF1Again, err := ResolveAlgorithmForChip(context.Background(), store, f1Chip, true, nil)
	if err != nil {
		t.Fatalf("Resolve STM32F103C8 with F4 cached: %v", err)
	}
	if resF1Again.Strategy != "builtin_direct" {
		t.Fatalf("STM32F4 FLM should NOT match STM32F103C8, got %+v", resF1Again)
	}
}

func TestRegressionMalformedFLMNoPanic(t *testing.T) {
	// Take a valid synthetic FLM and corrupt Phdr 1 to have Memsz=0 while Filesz=0x10 (previously triggered OOB panic!)
	flm := buildSyntheticARMFLM("Corrupt", 0x08000000, 64*1024, 256, 1024)
	// Phdr 1 is at offset 84..116: p_filesz=[16:20], p_memsz=[20:24], p_vaddr=[8:12]
	corrupt1 := append([]byte(nil), flm...)
	binary.LittleEndian.PutUint32(corrupt1[84+8:84+12], 0x90000000) // huge vaddr
	binary.LittleEndian.PutUint32(corrupt1[84+16:84+20], 0x10)      // filesz > 0
	binary.LittleEndian.PutUint32(corrupt1[84+20:84+24], 0)         // memsz = 0
	if _, err := ParseFLMBytes(corrupt1); err != nil {
		// Wait: memsz=0 is skipped in both loops cleanly, or returns error — either way MUST NOT panic!
	}

	// Corrupt Phdr 1 with Filesz > Memsz
	corrupt2 := append([]byte(nil), flm...)
	binary.LittleEndian.PutUint32(corrupt2[84+16:84+20], 0x200)
	binary.LittleEndian.PutUint32(corrupt2[84+20:84+24], 0x40)
	if _, err := ParseFLMBytes(corrupt2); err == nil {
		t.Fatalf("expected error for Filesz > Memsz")
	}

	// Corrupt Phdr 1 with uint32 address wraparound
	corrupt3 := append([]byte(nil), flm...)
	binary.LittleEndian.PutUint32(corrupt3[84+8:84+12], 0xFFFFFFF0)
	binary.LittleEndian.PutUint32(corrupt3[84+20:84+24], 0x40)
	if _, err := ParseFLMBytes(corrupt3); err == nil {
		t.Fatalf("expected error for Vaddr+Memsz wraparound")
	}
}

func TestRegressionPackSecurityAndShortRangeResponse(t *testing.T) {
	// 1. All curated pack URLs (including Nordic!) must strictly use HTTPS.
	for _, entry := range CuratedPackCatalog() {
		if !strings.HasPrefix(strings.ToLower(entry.PackURL), "https://") {
			t.Fatalf("curated pack %s uses non-HTTPS URL: %s", entry.ID, entry.PackURL)
		}
	}

	// 2. Plaintext external HTTP URLs must be rejected.
	store, err := NewAlgoStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAlgoStore: %v", err)
	}
	if _, err := store.PullOnline(context.Background(), "http://example.com/evil.pack", "", nil); err == nil {
		t.Fatalf("expected plaintext external HTTP pack URL to be rejected")
	}

	// 3. Short Range response from server must return error instead of panicking on slice bounds!
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Range", "bytes 0-39/1000")
		w.WriteHeader(http.StatusPartialContent)
		// Return a valid 30-byte local file header claiming 0 fn/extra, followed by ONLY 4 bytes (too short for compressedSize=500!)
		hdr := make([]byte, 34)
		binary.LittleEndian.PutUint32(hdr[0:4], 0x04034B50)
		_, _ = w.Write(hdr)
	}))
	defer srv.Close()

	_, err = store.fetchSingleZipEntryViaRange(context.Background(), srv.URL+"/short.pack", zipCDEntry{
		name:             "Flash/Test.FLM",
		method:           0,
		compressedSize:   500,
		uncompressedSize: 500,
		localHdrOffset:   0,
	})
	if err == nil {
		t.Fatalf("expected error on truncated server Range response, got nil")
	}
}

func TestRegressionLookupChipExactSubfamily(t *testing.T) {
	cases := []struct {
		query  string
		wantID string
	}{
		{"STM32F407VET6", "STM32F407VE"},
		{"STM32F407VGT6", "STM32F407VG"},
		{"STM32F407ZGT6", "STM32F407VG"},
		{"STM32F401CCU6", "STM32F401CC"},
		{"STM32F411CEU6", "STM32F401RE"},
		{"STM32F103C8T6", "STM32F103C8"},
		{"STM32F103ZET6", "STM32F103VE"},
		{"STM32G030F6P6", "STM32G030F6"},
		{"GD32F103CBT6", "GD32F103C8"},
		{"nRF52840", "nRF52832"},
	}
	for _, tc := range cases {
		got, ok := LookupChip(tc.query)
		if !ok {
			t.Fatalf("LookupChip(%q) returned not found", tc.query)
		}
		if got.ID != tc.wantID {
			t.Fatalf("LookupChip(%q) = %s (%s), want %s", tc.query, got.ID, got.Name, tc.wantID)
		}
	}
}

func TestRegressionBinZeroBaseAndRejectELF(t *testing.T) {
	// Explicit 0x00000000 base address (nRF52 / LPC) MUST NOT be overwritten to 0x08000000!
	img, err := ParseFirmwareBytes("nrf_app.bin", []byte{0x00, 0x20, 0x00, 0x20, 0x01, 0x01, 0x00, 0x00}, 0x00000000)
	if err != nil {
		t.Fatalf("ParseFirmwareBytes(base=0): %v", err)
	}
	if img.LowestAddress != 0x00000000 || img.Segments[0].Address != 0x00000000 {
		t.Fatalf("expected BIN base 0x00000000 preserved, got 0x%08X", img.LowestAddress)
	}
	rebased, err := img.RebaseBinary(0x08004000)
	if err != nil || rebased.LowestAddress != 0x08004000 || rebased.HighestAddress != 0x08004008 {
		t.Fatalf("RebaseBinary failed: img=%+v err=%v", rebased, err)
	}

	// Dragging .elf / .axf or ELF-magic file renamed to .bin MUST be rejected!
	if _, err := ParseFirmwareBytes("app.elf", []byte{0x01, 0x02, 0x03, 0x04}, DefaultBinBaseAddr); err == nil {
		t.Fatalf("expected .elf extension to be rejected")
	}
	if _, err := ParseFirmwareBytes("app.axf", []byte{0x01, 0x02, 0x03, 0x04}, DefaultBinBaseAddr); err == nil {
		t.Fatalf("expected .axf extension to be rejected")
	}
	if _, err := ParseFirmwareBytes("disguised.bin", []byte{0x7F, 'E', 'L', 'F', 1, 1, 1, 0}, DefaultBinBaseAddr); err == nil {
		t.Fatalf("expected ELF magic bytes disguised as .bin to be rejected")
	}
}

func TestPullSkipsExternalBoardFLMsAndMultiKeywordFilter(t *testing.T) {
	makeZip := func() []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		files := map[string][]byte{
			"CMSIS/Flash/MT25TL01G_STM32H747I-DISCO.FLM":   buildSyntheticARMFLM("MT25TL01G_DISCO", 0x90000000, 128<<20, 256, 4096),
			"CMSIS/Flash/MX25LM51245G_STM32H7B3I-EVAL.FLM": buildSyntheticARMFLM("MX25LM51245G_EVAL", 0x90000000, 64<<20, 256, 4096),
			"CMSIS/Flash/STM32H72x-73x_1024.FLM":           buildSyntheticARMFLM("STM32H72x-73x_1024", 0x08000000, 1024*1024, 1024, 128*1024),
			"CMSIS/Flash/STM32H730xx_128.FLM":              buildSyntheticARMFLM("STM32H730xx_128", 0x08000000, 128*1024, 1024, 128*1024),
			"CMSIS/Flash/STM32H7x_2048.FLM":                buildSyntheticARMFLM("STM32H7x_2048", 0x08000000, 2048*1024, 1024, 128*1024),
		}
		for name, raw := range files {
			fw, _ := zw.Create(name)
			_, _ = fw.Write(raw)
		}
		_ = zw.Close()
		return buf.Bytes()
	}

	packBytes := makeZip()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "Keil.STM32H7xx_DFP.3.1.1.pack", testZeroTime, bytes.NewReader(packBytes))
	}))
	defer srv.Close()

	// 1. Default pull (filter="") must skip external board QSPI/EVAL loaders and persist internal FLMs to catalog.json.
	dir1 := t.TempDir()
	store1, err := NewAlgoStore(dir1)
	if err != nil {
		t.Fatalf("NewAlgoStore: %v", err)
	}
	pulled1, err := store1.PullOnline(context.Background(), srv.URL+"/Keil.STM32H7xx_DFP.3.1.1.pack", "", nil)
	if err != nil {
		t.Fatalf("PullOnline default: %v", err)
	}
	if len(pulled1) != 3 {
		t.Fatalf("expected 3 internal FLMs (skipping 2 external loaders), got %d: %+v", len(pulled1), pulled1)
	}
	reloaded, err := NewAlgoStore(dir1)
	if err != nil || len(reloaded.List()) != 3 {
		t.Fatalf("expected catalog.json persistence of 3 FLMs, got %d err=%v", len(reloaded.List()), err)
	}

	// 2. Multi-keyword filter (comma-separated, as set by CustomChipPreset("STM32H723")) must pull ONLY those 2 FLMs.
	store2, _ := NewAlgoStore(t.TempDir())
	cPreset, ok := CustomChipPreset("STM32H723")
	if !ok || cPreset.PullFilter == "" {
		t.Fatalf("expected CustomChipPreset(STM32H723) to populate PullFilter, got %+v", cPreset)
	}
	pulled2, err := store2.PullOnline(context.Background(), srv.URL+"/Keil.STM32H7xx_DFP.3.1.1.pack", cPreset.PullFilter, nil)
	if err != nil {
		t.Fatalf("PullOnline multi-keyword: %v", err)
	}
	if len(pulled2) != 2 {
		t.Fatalf("expected 2 FLMs for %q, got %d", cPreset.PullFilter, len(pulled2))
	}

	// 3. Explicit external filter must still allow pulling an external board loader.
	store3, _ := NewAlgoStore(t.TempDir())
	pulled3, err := store3.PullOnline(context.Background(), srv.URL+"/Keil.STM32H7xx_DFP.3.1.1.pack", "MT25TL01G", nil)
	if err != nil || len(pulled3) != 1 || pulled3[0].FileName != "MT25TL01G_STM32H747I-DISCO.FLM" {
		t.Fatalf("expected explicit external filter to pull MT25TL01G, got %+v err=%v", pulled3, err)
	}
}

func TestSearchCatalogFullPartNumbers(t *testing.T) {
	store, err := NewAlgoStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewAlgoStore: %v", err)
	}
	cases := []struct {
		query  string
		wantID string
	}{
		{"STM32H723ZGT6", "Keil.STM32H7xx_DFP"},
		{"STM32H723", "Keil.STM32H7xx_DFP"},
		{"STM32F407VET6", "Keil.STM32F4xx_DFP"},
		{"STM32F103C8T6", "Keil.STM32F1xx_DFP"},
		{"GD32F103CBT6", "GigaDevice.GD32F10x_DFP"},
		{"PY32F003F18P6", "Puya.PY32F0xx_DFP"},
		{"N32G455REL7", "NSING.N32G45x_DFP"},
		{"N32G031C8", "NSING.N32G031_DFP"},
		{"HC32F460PETB", "HDSC.HC32F460"},
		{"HC32L136K8TA", "HDSC.HC32L136"},
		{"MM32F3277G9P", "MindMotion.MM32F3270_DFP"},
		{"MM32SPIN05PF", "MindMotion.MM32SPIN0x_DFP"},
	}
	for _, tc := range cases {
		hits := store.SearchCatalog(tc.query, 5)
		if len(hits) == 0 || hits[0].ID != tc.wantID {
			t.Errorf("SearchCatalog(%q): got %+v, want top=%s", tc.query, hits, tc.wantID)
		}
	}
}

func TestDomesticMCUCatalogLookupAndHTTPSPacks(t *testing.T) {
	// 1. Verify EVERY curated pack URL enforces HTTPS!
	for _, p := range CuratedPackCatalog() {
		if !strings.HasPrefix(p.PackURL, "https://") {
			t.Errorf("curated pack %s uses non-HTTPS URL: %s", p.ID, p.PackURL)
		}
	}
	// Verify MindMotion HTTP pack URL upgrades cleanly to HTTPS.
	if got := normalizeKeilPackURL("http://www.mindmotion.com.cn/Download/MDK_KEIL/MindMotion.MM32F103x8xB_DFP.1.4.8.pack"); !strings.HasPrefix(got, "https://") {
		t.Errorf("expected MindMotion URL upgraded to HTTPS, got %s", got)
	}

	// 2. Verify full part-number LookupChip across all 6 newly added domestic families!
	parts := []struct {
		query  string
		wantID string
		wantOB string
	}{
		{"N32G455REL7", "N32G455RE", "n32"},
		{"N32G430C8L7", "N32G430C8", "n32"},
		{"N32G031K8", "N32G031C8", "n32"},
		{"HC32F460PETB", "HC32F460JE", "hc32m4"},
		{"HC32F4A0SITB", "HC32F4A0PI", "hc32m4"},
		{"HC32L136K8TA", "HC32L136K8", "hc32m0"},
		{"HC32L196PCTA", "HC32L196PC", "hc32m0"},
		{"MM32F3277G9P", "MM32F3277G", "mm32"},
		{"MM32F103C8T6", "MM32F103CB", "mm32"},
		{"MM32SPIN05PF", "MM32SPIN05", "mm32"},
		{"HK32F030MF4P6", "HK32F030MF4P6", "hk32"},
		{"HK32F030MJ4M6", "HK32F030MF4P6", "hk32"},
		{"HK32F030C8T6", "HK32F030C8", "hk32"},
		{"HK32F103C8T6", "HK32F103C8", "hk32"},
		{"AT32F403ARGT7", "AT32F403ARGT7", "at32"},
		{"AT32F421C8T7", "AT32F421C8T7", "at32"},
		{"AT32F423RCT7", "AT32F423RCT7", "at32"},
		{"AT32F435ZMT7", "AT32F435ZMT7", "at32"},
		{"AGM32PF100", "AGM32PF100", "agm32"},
		{"AG32VF407", "AG32VF407", "agm32"},
	}
	for _, tc := range parts {
		got, ok := LookupChip(tc.query)
		if !ok || got.ID != tc.wantID || got.OBKind != tc.wantOB {
			t.Errorf("LookupChip(%q): got ok=%v ID=%q OB=%q, want ID=%q OB=%q", tc.query, ok, got.ID, got.OBKind, tc.wantID, tc.wantOB)
		}
	}
}

var testZeroTime = time.Time{}
