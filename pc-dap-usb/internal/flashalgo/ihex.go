package flashalgo

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Segment represents a contiguous region of target Flash memory to program.
type Segment struct {
	Address uint32 `json:"address"`
	Data    []byte `json:"-"`
	Size    int    `json:"size"`
}

// FirmwareImage holds parsed and merged memory segments from an Intel HEX (.hex/.ihex) or binary (.bin) file.
type FirmwareImage struct {
	Format         string    `json:"format"` // "ihex" | "bin"
	FileName       string    `json:"fileName"`
	Segments       []Segment `json:"segments"`
	TotalBytes     int       `json:"totalBytes"`
	LowestAddress  uint32    `json:"lowestAddress"`
	HighestAddress uint32    `json:"highestAddress"`
	EntryAddress   *uint32   `json:"entryAddress,omitempty"`
}

// DefaultBinBaseAddr is the default Flash base address for raw .bin files when the caller
// does not specify an explicit base address.
const DefaultBinBaseAddr uint32 = 0x08000000

// ParseFirmwareFile loads either an Intel HEX (.hex/.ihex) or raw binary (.bin, at binBaseAddr) from disk.
// binBaseAddr is honored verbatim (including 0x00000000 for nRF52 / LPC / CW32).
func ParseFirmwareFile(path string, binBaseAddr uint32) (*FirmwareImage, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseFirmwareBytes(filepath.Base(path), raw, binBaseAddr)
}

// ParseFirmwareBytes auto-detects Intel HEX vs raw binary (by extension or ':' header).
// Rejects non-raw formats like ELF/AXF/ZIP/Pack so executable headers are never flashed by mistake.
// binBaseAddr is used verbatim (including 0x00000000).
func ParseFirmwareBytes(fileName string, raw []byte, binBaseAddr uint32) (*FirmwareImage, error) {
	if len(raw) == 0 {
		return nil, errors.New("固件文件为空")
	}
	ext := strings.ToLower(filepath.Ext(fileName))
	switch ext {
	case ".elf", ".axf", ".out", ".o", ".a":
		return nil, fmt.Errorf("不支持直接烧录 %s (ELF/AXF) 可执行文件，请先在编译工具中导出 .hex 或 .bin 固件", ext)
	case ".flm", ".pack", ".zip", ".rar", ".7z", ".pdf", ".exe", ".dll":
		return nil, fmt.Errorf("文件类型 %s 不是可烧录固件，请选择 .hex 或 .bin 文件", ext)
	}
	if len(raw) >= 4 && bytes.Equal(raw[:4], []byte{0x7F, 'E', 'L', 'F'}) {
		return nil, errors.New("检测到 ELF/AXF 可执行镜像文件头 (0x7F 'ELF')，不能按原始 BIN 直接烧录；请先导出 .hex 或 .bin 文件")
	}
	if len(raw) >= 4 && raw[0] == 'P' && raw[1] == 'K' && (raw[2] == 0x03 || raw[2] == 0x05) {
		return nil, errors.New("检测到 ZIP / CMSIS-Pack 压缩归档文件头，不能作为固件直接烧录")
	}

	trimmed := bytes.TrimLeft(raw, " \t\r\n\xef\xbb\xbf")
	isHex := ext == ".hex" || ext == ".ihex" || ext == ".ihx" ||
		(ext != ".bin" && len(trimmed) > 0 && trimmed[0] == ':')

	if isHex {
		img, err := ParseIntelHex(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		img.FileName = fileName
		return img, nil
	}

	if uint64(binBaseAddr)+uint64(len(raw)) > 0x100000000 {
		return nil, fmt.Errorf("BIN 基址 0x%08X 加上文件长度 %d 超出 32 位地址空间", binBaseAddr, len(raw))
	}
	dataCopy := append([]byte(nil), raw...)
	return &FirmwareImage{
		Format:         "bin",
		FileName:       fileName,
		Segments:       []Segment{{Address: binBaseAddr, Data: dataCopy, Size: len(dataCopy)}},
		TotalBytes:     len(dataCopy),
		LowestAddress:  binBaseAddr,
		HighestAddress: binBaseAddr + uint32(len(dataCopy)),
	}, nil
}

// RebaseBinary returns a shallow-cloned FirmwareImage with its binary segment relocated to newBase.
// Returns an error if the image is not raw binary format or overflows the 32-bit address space.
func (img *FirmwareImage) RebaseBinary(newBase uint32) (*FirmwareImage, error) {
	if img == nil || len(img.Segments) == 0 {
		return nil, errors.New("固件镜像为空")
	}
	if img.Format != "bin" {
		return nil, errors.New("仅原始 .bin 镜像支持修改烧录基址（Intel HEX 已自带绝对地址）")
	}
	dataLen := uint64(len(img.Segments[0].Data))
	if uint64(newBase)+dataLen > 0x100000000 {
		return nil, fmt.Errorf("BIN 基址 0x%08X 加上文件长度 %d 超出 32 位地址空间", newBase, dataLen)
	}
	cp := *img
	cp.Segments = make([]Segment, 1)
	cp.Segments[0] = Segment{
		Address: newBase,
		Data:    img.Segments[0].Data,
		Size:    len(img.Segments[0].Data),
	}
	cp.LowestAddress = newBase
	cp.HighestAddress = newBase + uint32(dataLen)
	return &cp, nil
}

// ParseIntelHex parses an Intel HEX stream (records 00, 01, 02, 03, 04, 05), verifies line checksums,
// and merges contiguous segments.
func ParseIntelHex(r io.Reader) (*FirmwareImage, error) {
	scanner := bufio.NewScanner(r)
	// Support long Intel HEX lines up to 64 KiB
	scanner.Buffer(make([]byte, 4096), 128*1024)

	var (
		rawSegs   []Segment
		upperBase uint32
		entryAddr *uint32
		seenEOF   bool
		lineNum   int
	)

	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		// Strip UTF-8 BOM on line 1 if present
		if lineNum == 1 {
			line = strings.TrimPrefix(line, "\xef\xbb\xbf")
		}
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if line[0] != ':' {
			return nil, fmt.Errorf("HEX 第 %d 行格式错误：缺少起始 ':'", lineNum)
		}
		if len(line) < 11 || (len(line)-1)%2 != 0 {
			return nil, fmt.Errorf("HEX 第 %d 行长度无效", lineNum)
		}

		rec, err := hex.DecodeString(line[1:])
		if err != nil {
			return nil, fmt.Errorf("HEX 第 %d 行包含非十六进制字符: %w", lineNum, err)
		}
		byteCount := int(rec[0])
		if len(rec) != 5+byteCount {
			return nil, fmt.Errorf("HEX 第 %d 行字节计数不匹配 (声明 %d, 实际 %d)", lineNum, byteCount, len(rec)-5)
		}

		var sum uint8
		for _, b := range rec {
			sum += b
		}
		if sum != 0 {
			return nil, fmt.Errorf("HEX 第 %d 行校验和错误 (sum=0x%02X)", lineNum, sum)
		}

		addr16 := uint32(binary.BigEndian.Uint16(rec[1:3]))
		recType := rec[3]
		payload := rec[4 : 4+byteCount]

		switch recType {
		case 0x00: // Data
			if byteCount == 0 {
				continue
			}
			fullAddr := upperBase + addr16
			if len(rawSegs) > 0 {
				last := &rawSegs[len(rawSegs)-1]
				if last.Address+uint32(len(last.Data)) == fullAddr {
					last.Data = append(last.Data, payload...)
					last.Size = len(last.Data)
					continue
				}
			}
			buf := append([]byte(nil), payload...)
			rawSegs = append(rawSegs, Segment{
				Address: fullAddr,
				Data:    buf,
				Size:    len(buf),
			})

		case 0x01: // End Of File
			seenEOF = true

		case 0x02: // Extended Segment Address
			if byteCount != 2 {
				return nil, fmt.Errorf("HEX 第 %d 行类型 02 长度须为 2", lineNum)
			}
			upperBase = uint32(binary.BigEndian.Uint16(payload)) << 4

		case 0x03: // Start Segment Address (CS:IP)
			if byteCount == 4 {
				cs := uint32(binary.BigEndian.Uint16(payload[0:2]))
				ip := uint32(binary.BigEndian.Uint16(payload[2:4]))
				v := (cs << 4) + ip
				entryAddr = &v
			}

		case 0x04: // Extended Linear Address
			if byteCount != 2 {
				return nil, fmt.Errorf("HEX 第 %d 行类型 04 长度须为 2", lineNum)
			}
			upperBase = uint32(binary.BigEndian.Uint16(payload)) << 16

		case 0x05: // Start Linear Address (EIP)
			if byteCount == 4 {
				v := binary.BigEndian.Uint32(payload)
				entryAddr = &v
			}
		}
		if seenEOF {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("读取 HEX 流失败: %w", err)
	}
	if !seenEOF {
		return nil, errors.New("HEX 文件缺少结束记录 (:00000001FF)")
	}
	if len(rawSegs) == 0 {
		return nil, errors.New("HEX 文件未包含任何有效数据段")
	}

	merged, err := sortAndMergeSegments(rawSegs)
	if err != nil {
		return nil, err
	}

	img := &FirmwareImage{
		Format:         "ihex",
		Segments:       merged,
		LowestAddress:  merged[0].Address,
		HighestAddress: merged[len(merged)-1].Address + uint32(len(merged[len(merged)-1].Data)),
		EntryAddress:   entryAddr,
	}
	for _, s := range merged {
		img.TotalBytes += len(s.Data)
	}
	return img, nil
}

func sortAndMergeSegments(segs []Segment) ([]Segment, error) {
	sort.SliceStable(segs, func(i, j int) bool {
		return segs[i].Address < segs[j].Address
	})
	out := make([]Segment, 0, len(segs))
	for _, s := range segs {
		if len(s.Data) == 0 {
			continue
		}
		if len(out) == 0 {
			out = append(out, s)
			continue
		}
		last := &out[len(out)-1]
		lastEnd := last.Address + uint32(len(last.Data))
		if s.Address < lastEnd {
			// Allow identical overlap; reject conflicting bytes at the same address.
			overlap := int(lastEnd - s.Address)
			checkLen := overlap
			if checkLen > len(s.Data) {
				checkLen = len(s.Data)
			}
			offInLast := len(last.Data) - overlap
			if !bytes.Equal(last.Data[offInLast:offInLast+checkLen], s.Data[:checkLen]) {
				return nil, fmt.Errorf("HEX 数据段在地址 0x%08X 存在冲突覆盖", s.Address)
			}
			if len(s.Data) > overlap {
				last.Data = append(last.Data, s.Data[overlap:]...)
				last.Size = len(last.Data)
			}
			continue
		}
		if s.Address == lastEnd {
			last.Data = append(last.Data, s.Data...)
			last.Size = len(last.Data)
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// CRC32 computes the IEEE CRC32 over all data segments in address order.
func (img *FirmwareImage) CRC32() uint32 {
	if img == nil {
		return 0
	}
	h := crc32.NewIEEE()
	for _, s := range img.Segments {
		_, _ = h.Write(s.Data)
	}
	return h.Sum32()
}

// RawBytes concatenates a single contiguous byte buffer from LowestAddress..HighestAddress
// (filling inter-segment holes with 0xFF) for exporting as a raw .bin file.
func (img *FirmwareImage) RawBytes() []byte {
	if img == nil || len(img.Segments) == 0 {
		return nil
	}
	if len(img.Segments) == 1 {
		return append([]byte(nil), img.Segments[0].Data...)
	}
	span := img.HighestAddress - img.LowestAddress
	if span > 16<<20 {
		// Safety cap: concatenate segments directly if address span is huge (e.g. Flash + OptionBytes)
		out := make([]byte, 0, img.TotalBytes)
		for _, s := range img.Segments {
			out = append(out, s.Data...)
		}
		return out
	}
	out := bytes.Repeat([]byte{0xFF}, int(span))
	for _, s := range img.Segments {
		off := s.Address - img.LowestAddress
		copy(out[off:], s.Data)
	}
	return out
}

func formatIntelHexRecord(addr16 uint16, recType uint8, data []byte) string {
	n := len(data)
	buf := make([]byte, 4+n+1)
	buf[0] = uint8(n)
	buf[1] = uint8(addr16 >> 8)
	buf[2] = uint8(addr16)
	buf[3] = recType
	copy(buf[4:], data)
	var sum uint8
	for i := 0; i < 4+n; i++ {
		sum += buf[i]
	}
	buf[4+n] = uint8(0) - sum
	return ":" + strings.ToUpper(hex.EncodeToString(buf))
}

// EncodeIntelHex serializes all segments of a FirmwareImage into standard Intel HEX (32-bit I32HEX).
func EncodeIntelHex(img *FirmwareImage) string {
	if img == nil || len(img.Segments) == 0 {
		return ":00000001FF\r\n"
	}
	var sb strings.Builder
	var lastUpper uint32 = 0xFFFFFFFF
	for _, seg := range img.Segments {
		writeIntelHexRange(&sb, seg.Address, seg.Data, &lastUpper)
	}
	if img.EntryAddress != nil {
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], *img.EntryAddress)
		sb.WriteString(formatIntelHexRecord(0, 0x05, b[:]))
		sb.WriteString("\r\n")
	}
	sb.WriteString(":00000001FF\r\n")
	return sb.String()
}

func writeIntelHexRange(sb *strings.Builder, startAddr uint32, data []byte, lastUpper *uint32) {
	const recSize = 16
	for off := 0; off < len(data); {
		absAddr := startAddr + uint32(off)
		upper := absAddr >> 16
		if upper != *lastUpper {
			var u [2]byte
			binary.BigEndian.PutUint16(u[:], uint16(upper))
			sb.WriteString(formatIntelHexRecord(0, 0x04, u[:]))
			sb.WriteString("\r\n")
			*lastUpper = upper
		}
		// Never cross a 64 KiB boundary within one type-00 record!
		remIn64K := int(0x10000 - (absAddr & 0xFFFF))
		chunk := len(data) - off
		if chunk > recSize {
			chunk = recSize
		}
		if chunk > remIn64K {
			chunk = remIn64K
		}
		sb.WriteString(formatIntelHexRecord(uint16(absAddr&0xFFFF), 0x00, data[off:off+chunk]))
		sb.WriteString("\r\n")
		off += chunk
	}
}

// EncodeIntelHexSlice encodes a single window of bytes as Intel HEX lines for paginated UI display.
func EncodeIntelHexSlice(startAddr uint32, data []byte, includeEOF bool) []string {
	var sb strings.Builder
	var lastUpper uint32 = 0xFFFFFFFF
	writeIntelHexRange(&sb, startAddr, data, &lastUpper)
	if includeEOF {
		sb.WriteString(":00000001FF\r\n")
	}
	raw := strings.TrimRight(sb.String(), "\r\n")
	if raw == "" {
		return []string{}
	}
	return strings.Split(raw, "\r\n")
}

// ByteAt returns the byte at `absAddr` if present in any segment.
func (img *FirmwareImage) ByteAt(absAddr uint32) (byte, bool) {
	if img == nil {
		return 0, false
	}
	for _, s := range img.Segments {
		if absAddr >= s.Address && absAddr < s.Address+uint32(len(s.Data)) {
			return s.Data[absAddr-s.Address], true
		}
	}
	return 0, false
}

// FindSegmentForAddress returns the segment index and byte offset covering `absAddr`.
func (img *FirmwareImage) FindSegmentForAddress(absAddr uint32) (segIdx int, offset int, ok bool) {
	if img == nil {
		return 0, 0, false
	}
	for i, s := range img.Segments {
		end := s.Address + uint32(len(s.Data))
		if absAddr >= s.Address && absAddr < end {
			return i, int(absAddr - s.Address), true
		}
	}
	return 0, 0, false
}

// FindBytes searches for `needle` across segments starting after (startSeg, startOff).
func (img *FirmwareImage) FindBytes(needle []byte, startSeg, startOff int) (segIdx int, offset int, found bool) {
	if img == nil || len(needle) == 0 || len(img.Segments) == 0 {
		return 0, 0, false
	}
	if startSeg < 0 || startSeg >= len(img.Segments) {
		startSeg, startOff = 0, 0
	}
	// Search from (startSeg, startOff) to end, then wrap around from (0, 0).
	for pass := 0; pass < 2; pass++ {
		sBegin := startSeg
		sEnd := len(img.Segments)
		if pass == 1 {
			sBegin = 0
			sEnd = startSeg + 1
		}
		for i := sBegin; i < sEnd; i++ {
			data := img.Segments[i].Data
			from := 0
			if pass == 0 && i == startSeg {
				from = startOff
				if from < 0 {
					from = 0
				}
				if from >= len(data) {
					continue
				}
			}
			if idx := bytes.Index(data[from:], needle); idx >= 0 {
				return i, from + idx, true
			}
		}
	}
	return 0, 0, false
}

// NextNonFFOffset returns the first offset >= startOff in segIdx that is not 0xFF (aligned down to 16 bytes).
func (img *FirmwareImage) NextNonFFOffset(segIdx, startOff int) (int, bool) {
	if img == nil || segIdx < 0 || segIdx >= len(img.Segments) {
		return 0, false
	}
	data := img.Segments[segIdx].Data
	if startOff < 0 {
		startOff = 0
	}
	for i := startOff; i < len(data); i++ {
		if data[i] != 0xFF {
			return i &^ 0xF, true
		}
	}
	return 0, false
}
