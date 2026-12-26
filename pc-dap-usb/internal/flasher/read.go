package flasher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

// ReadOptions configures reading target MCU Flash memory into a FirmwareImage (displayable as HEX/ASCII).
type ReadOptions struct {
	StartAddress uint32
	StartSet     bool   // StartAddress was given explicitly; 0 is a real Flash base on CW32, nRF52 and others
	Length       uint32 // 0 = auto from chip.FlashSizeKB (fallback 64 KiB)
	ChipOverride *dap.TargetChipInfo
	Progress     func(ProgressEvent)
}

// ReadResult holds the readback firmware image and metadata.
type ReadResult struct {
	Chip      dap.TargetChipInfo       `json:"chip"`
	Image     *flashalgo.FirmwareImage `json:"image"`
	CRC32     uint32                   `json:"crc32"`
	ElapsedMS int64                    `json:"elapsedMs"`
}

// ReadTargetFlash reads Flash contents from the connected MCU over USB (physical/virtual) or Remote DAP-MUX.
// If the target core was running before readback, it automatically resumes execution when finished.
func ReadTargetFlash(ctx context.Context, swd *dap.Client, opts ReadOptions) (*ReadResult, error) {
	started := time.Now()
	emitProgress(opts.Progress, "connect", 3, "正在连接并识别目标芯片...")

	defer swd.PreserveRunState(ctx)()

	chip, err := swd.IdentifyTarget(ctx)
	if err != nil {
		return nil, err
	}
	mergeChipOverride(&chip, opts.ChipOverride)

	startAddr := opts.StartAddress
	if !opts.StartSet && startAddr == 0 {
		startAddr = chip.FlashBase
	}
	if startAddr&0x3 != 0 {
		return nil, fmt.Errorf("读取起始地址必须 4 字节对齐，当前 0x%08X", startAddr)
	}

	readLen := opts.Length
	if readLen == 0 {
		if chip.FlashSizeKB > 0 {
			readLen = chip.FlashSizeKB * 1024
		} else {
			readLen = 64 * 1024
		}
	}
	const maxReadBytes = 4 * 1024 * 1024
	if readLen > maxReadBytes {
		return nil, fmt.Errorf("单次读取长度不能超过 4 MB (当前 %d 字节)", readLen)
	}
	alignedLen := (readLen + 3) & ^uint32(3)

	_ = swd.Halt(ctx)
	emitProgress(opts.Progress, "read", 8, "开始读取 %s Flash: 0x%08X (%d KB)...", chip.Name, startAddr, alignedLen/1024)

	out := make([]byte, alignedLen)
	const window = 4096
	for off := uint32(0); off < alignedLen; off += window {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		chunk := alignedLen - off
		if chunk > window {
			chunk = window
		}
		data, rerr := swd.ReadMemBlock(ctx, startAddr+off, int(chunk))
		if rerr != nil {
			swd.ClearStickyErrors(ctx)
			if dap.IsFault(rerr) {
				if off == 0 {
					return nil, errors.New("读取 Flash 被目标总线拒绝 (SWD FAULT)：目标芯片可能已开启读保护 (RDP Level 1)，或起始地址无效")
				}
				return nil, fmt.Errorf("读取到地址 0x%08X 处发生总线故障 (SWD FAULT)：读取范围可能超出了该芯片实际 Flash 容量", startAddr+off)
			}
			return nil, fmt.Errorf("读取 Flash 0x%08X 失败: %w", startAddr+off, rerr)
		}
		copy(out[off:off+chunk], data)
		pct := 8 + int((uint64(off+chunk)*88)/uint64(alignedLen))
		if off == 0 || off+chunk == alignedLen || ((off/window)%4 == 0) {
			emitProgress(opts.Progress, "read", pct, "正在读取芯片 Flash: 0x%08X (%d / %d B)...", startAddr+off+chunk, off+chunk, alignedLen)
		}
	}

	out = out[:readLen]
	safeName := strings.NewReplacer(" ", "_", "/", "_", "\\", "_", "(", "", ")", "").Replace(chip.Name)
	if safeName == "" {
		safeName = "target"
	}
	img := &flashalgo.FirmwareImage{
		Format:   "ihex",
		FileName: fmt.Sprintf("%s_0x%08X_%dKB.hex", safeName, startAddr, maxInt(int(readLen/1024), 1)),
		Segments: []flashalgo.Segment{{
			Address: startAddr,
			Data:    out,
			Size:    len(out),
		}},
		TotalBytes:     len(out),
		LowestAddress:  startAddr,
		HighestAddress: startAddr + readLen,
	}
	crc := img.CRC32()
	elapsed := time.Since(started).Milliseconds()
	emitProgress(opts.Progress, "done", 100, "芯片 Flash 读取完成！共 %d 字节 (CRC32=0x%08X)，耗时 %.2fs",
		len(out), crc, float64(elapsed)/1000.0)

	return &ReadResult{
		Chip:      chip,
		Image:     img,
		CRC32:     crc,
		ElapsedMS: elapsed,
	}, nil
}

func mergeChipOverride(dst *dap.TargetChipInfo, ov *dap.TargetChipInfo) {
	MergeChipOverride(dst, ov)
}

// MergeChipOverride merges an explicitly chosen ChipPreset override into an auto-probed TargetChipInfo.
// It fills missing fields on generic targets and also lets domestic STM32-pin-compatible presets
// (e.g. HK32F030M, HK32F030, MM32F103, N32G45x, AT32) override a generic STM32F0/F1 probe when chosen explicitly.
func MergeChipOverride(dst *dap.TargetChipInfo, ov *dap.TargetChipInfo) {
	if dst == nil || ov == nil {
		return
	}
	isCompatibleCloneOverride := ov.Vendor != "" && ov.Vendor != "STMicroelectronics" &&
		ov.OBKind != dap.OBKindNone &&
		(dst.OBKind == dap.OBKindNone || dst.OBKind == dap.OBKindSTM32F1)

	if dst.OBKind == dap.OBKindNone && ov.OBKind != dap.OBKindNone {
		dst.OBKind = ov.OBKind
	} else if isCompatibleCloneOverride {
		dst.OBKind = ov.OBKind
		if ov.Family != "" {
			dst.Family = ov.Family
		}
		if ov.Name != "" {
			dst.Name = ov.Name
		}
		if ov.Vendor != "" {
			dst.Vendor = ov.Vendor
		}
	}
	if dst.Family == "Cortex-M" || dst.Family == "" {
		if ov.Family != "" {
			dst.Family = ov.Family
		}
		if ov.Name != "" {
			dst.Name = ov.Name
		}
		if ov.Vendor != "" {
			dst.Vendor = ov.Vendor
		}
	}
	if dst.FlashSizeKB == 0 && ov.FlashSizeKB > 0 {
		dst.FlashSizeKB = ov.FlashSizeKB
	}
	if ov.Family != "" && dst.Family == ov.Family {
		// Honor explicit FlashBase = 0x00000000 for CW32 / HC32 / nRF52 / LPC presets!
		dst.FlashBase = ov.FlashBase
	}
	if ov.RAMBase != 0 && dst.RAMBase == 0x20000000 {
		dst.RAMBase = ov.RAMBase
	}
	if ov.RAMSize >= 2048 && (dst.Family == ov.Family || dst.RAMSize == 0) {
		dst.RAMSize = ov.RAMSize
	}
	if len(dst.AlgoKeywords) == 0 && len(ov.AlgoKeywords) > 0 {
		dst.AlgoKeywords = ov.AlgoKeywords
	}
}
