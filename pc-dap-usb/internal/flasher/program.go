package flasher

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

// EraseMode selects sector-only erase or full-chip mass erase before programming.
type EraseMode string

const (
	EraseSector EraseMode = "sector"
	EraseChip   EraseMode = "chip"
)

// ProgressEvent reports real-time flashing / protection progress to GUI SSE or CLI stdout.
type ProgressEvent struct {
	Stage   string `json:"stage"`   // "connect" | "unlock" | "load_algo" | "erase" | "program" | "verify" | "protect" | "reset" | "done"
	Percent int    `json:"percent"` // 0..100
	Message string `json:"message"`
}

// FlashOptions configures a complete firmware flashing session.
type FlashOptions struct {
	Image            *flashalgo.FirmwareImage
	FLM              *flashalgo.ParsedFLM
	AlgoName         string
	ChipOverride     *dap.TargetChipInfo
	RAMBase          uint32
	RAMSize          uint32
	EraseMode        EraseMode
	Verify           bool
	ResetAfter       bool
	AutoUnlockBefore bool             // Automatically remove RDP/WRP before flashing if target is locked
	PostProtection   *ProtectionPatch // Optional Read/Write protection applied after verify
	Progress         func(ProgressEvent)
	// ConfirmRDPUnlock, when set, is asked before auto-unlock removes read protection,
	// which mass-erases the chip.
	ConfirmRDPUnlock func(*ProtectionStatus) error
}

// FlashResult summarizes a completed flashing session.
type FlashResult struct {
	Chip           dap.TargetChipInfo `json:"chip"`
	AlgorithmUsed  string             `json:"algorithmUsed"`
	BytesWritten   int                `json:"bytesWritten"`
	PagesWritten   int                `json:"pagesWritten"`
	SectorsErased  int                `json:"sectorsErased"`
	Verified       bool               `json:"verified"`
	ElapsedMS      int64              `json:"elapsedMs"`
	PostProtection *ProtectionStatus  `json:"postProtection,omitempty"`
}

func emitProgress(cb func(ProgressEvent), stage string, pct int, format string, args ...any) {
	if cb == nil {
		return
	}
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	cb(ProgressEvent{
		Stage:   stage,
		Percent: pct,
		Message: fmt.Sprintf(format, args...),
	})
}

// ExecuteFlash runs the complete workflow over an already-connected dap.Client:
// Identify -> Optional Auto-Unlock -> Erase -> Program -> Optional Verify -> Optional Post-Protection -> Reset.
func ExecuteFlash(ctx context.Context, swd *dap.Client, opts FlashOptions) (*FlashResult, error) {
	if opts.Image == nil || len(opts.Image.Segments) == 0 {
		return nil, errors.New("未提供需要烧录的有效 HEX/BIN 固件数据")
	}
	started := time.Now()
	emitProgress(opts.Progress, "connect", 4, "正在识别目标芯片与调试端口...")

	chip, err := swd.IdentifyTarget(ctx)
	if err != nil {
		return nil, err
	}
	if err := checkChipSelection(chip, opts.ChipOverride); err != nil {
		return nil, err
	}
	mergeChipOverride(&chip, opts.ChipOverride)
	emitProgress(opts.Progress, "connect", 8, "已识别目标芯片: %s (%s, DPIDR=0x%08X)", chip.Name, chip.CoreName, chip.DPIDR)

	// Optional pre-flash protection check & auto-unlock
	if chip.OBKind != dap.OBKindNone {
		if st, serr := ReadProtection(ctx, swd, chip); serr == nil && st.Supported {
			// CW32 PAGELOCK and HC32 M0+ SLOCK reset to 0x0000 (all locked) on every MCU reset and are unlocked on the fly by FLM algorithms;
			// only treat non-volatile write protection (or active read protection) as a pre-flash blocker.
			wrpBlocksFlash := st.WRPActive && chip.OBKind != dap.OBKindCW32 && chip.OBKind != dap.OBKindHC32M0
			if st.RDPActive || wrpBlocksFlash {
				if !opts.AutoUnlockBefore {
					return nil, fmt.Errorf("目标芯片当前处于保护状态 (%s; %s)，请勾选「烧录前自动解除保护」或先在保护设置中解锁", st.RDPText, st.WRPText)
				}
				emitProgress(opts.Progress, "unlock", 12, "检测到芯片已开启保护 (%s / %s)，正在自动解锁...", st.RDPText, st.WRPText)
				unlockPatch := ProtectionPatch{
					RDP: RDPModeKeep,
					WRP: WRPModeKeep,
				}
				if st.RDPActive {
					if opts.ConfirmRDPUnlock != nil {
						if err := opts.ConfirmRDPUnlock(st); err != nil {
							return nil, err
						}
					}
					unlockPatch.RDP = RDPModeLevel0
				}
				if wrpBlocksFlash {
					unlockPatch.WRP = WRPModeNone
				}
				after, uerr := ApplyProtection(ctx, swd, chip, unlockPatch, nil)
				if uerr != nil {
					return nil, fmt.Errorf("自动解除芯片读/写保护失败: %w", uerr)
				}
				if unlockPatch.RDP == RDPModeLevel0 && after.Supported && after.RDPActive {
					return nil, fmt.Errorf("自动解除读保护后读回仍为受保护状态 (%s)，请给目标板断电重新上电后重试", after.RDPText)
				}
				// Re-establish clean SWD halt state after Option-Byte reload reset
				_, _ = swd.ConnectSWD(ctx, 2_000_000)
				_ = swd.ResetHalt(ctx)
				emitProgress(opts.Progress, "unlock", 18, "已解除芯片读/写保护")
			}
		}
	}

	var res *FlashResult
	if opts.FLM != nil {
		ramBase := opts.RAMBase
		if ramBase == 0 {
			ramBase = chip.RAMBase
		}
		if ramBase == 0 {
			ramBase = 0x20000000
		}
		ramSize := opts.RAMSize
		if ramSize == 0 {
			ramSize = chip.RAMSize
		}
		if ramSize < 2048 {
			ramSize = 8192
		}
		res, err = programViaFLM(ctx, swd, chip, opts, ramBase, ramSize)
	} else {
		// Try built-in direct register flasher for common STM32F0/F1/GD32F1/CH32F1/APM32F1 & STM32G0
		res, err = programBuiltInDirect(ctx, swd, chip, opts)
	}
	if err != nil {
		return nil, err
	}

	// Optional post-flash Read/Write protection
	if opts.PostProtection != nil && (opts.PostProtection.RDP != RDPModeKeep || opts.PostProtection.WRP != WRPModeKeep) {
		emitProgress(opts.Progress, "protect", 94, "烧录校验通过，正在写入读保护 / 写保护选项字节...")
		pst, perr := ApplyProtection(ctx, swd, chip, *opts.PostProtection, nil)
		if perr != nil {
			return res, fmt.Errorf("固件已烧录成功，但设置读/写保护失败: %w", perr)
		}
		res.PostProtection = pst
	}

	if opts.ResetAfter {
		emitProgress(opts.Progress, "reset", 98, "正在复位并启动目标芯片...")
		_ = swd.ResetAndRun(ctx)
	}

	res.ElapsedMS = time.Since(started).Milliseconds()
	emitProgress(opts.Progress, "done", 100, "烧录完成！共写入 %d 字节 (%d 页)，耗时 %.2fs",
		res.BytesWritten, res.PagesWritten, float64(res.ElapsedMS)/1000.0)
	return res, nil
}

// checkChipSelection rejects a selected ST part whose family or flash layout differs from the
// silicon identified by DBGMCU DEV_ID: its algorithm would erase the wrong sectors. Clones and
// unrecognised targets are not judged.
func checkChipSelection(probed dap.TargetChipInfo, ov *dap.TargetChipInfo) error {
	if ov == nil || ov.Vendor != "STMicroelectronics" || probed.DevID == 0 ||
		!strings.HasPrefix(probed.Family, "STM32") || !strings.HasPrefix(ov.Family, "STM32") {
		return nil
	}
	mismatch := probed.Family != ov.Family
	if !mismatch {
		want, got := selectedFlashLayout(ov.Name), probedFlashLayout(probed.DevID)
		mismatch = want != "" && got != "" && want != got
	}
	if !mismatch {
		return nil
	}
	return fmt.Errorf("所选型号 %s 与实际连接的芯片 %s (DEV_ID=0x%03X) 不一致，已拒绝烧录以免擦错扇区。请选择正确型号或改用自动识别", ov.Name, probed.Name, probed.DevID)
}

func probedFlashLayout(devID uint16) string {
	switch devID {
	case 0x450:
		return "h74"
	case 0x480:
		return "h7a"
	case 0x483:
		return "h72"
	case 0x449, 0x451:
		return "f7"
	case 0x452:
		return "f72"
	case 0x470, 0x471:
		return "l4+"
	case 0x415, 0x435, 0x461, 0x462, 0x464:
		return "l4"
	}
	return ""
}

func selectedFlashLayout(name string) string {
	name = strings.ToUpper(name)
	i := strings.Index(name, "STM32")
	if i < 0 || len(name) < i+8 {
		return ""
	}
	switch line := name[i+5 : i+8]; {
	case line == "H74", line == "H75":
		return "h74"
	case line == "H7A", line == "H7B":
		return "h7a"
	case line == "H72", line == "H73":
		return "h72"
	case line == "F74", line == "F75", line == "F76", line == "F77":
		return "f7"
	case line == "F72", line == "F73":
		return "f72"
	case line == "L4R", line == "L4S", line == "L4P", line == "L4Q":
		return "l4+"
	case strings.HasPrefix(line, "L4"):
		return "l4"
	}
	return ""
}

type ramLayout struct {
	codeAddr   uint32
	staticBase uint32
	bkptAddr   uint32
	stackPtr   uint32
	bufAddr    uint32
	bufSize    uint32
}

type alignedPage struct {
	addr uint32
	data []byte
}

const (
	maxAlignedPages  = 16384
	maxExpandedBytes = 32 << 20 // 32 MiB ceiling to prevent sparse-HEX OOM amplification
)

// packSegmentsIntoPages aligns arbitrary Intel HEX segments onto Flash page boundaries,
// filling unwritten intra-page gaps with `valEmpty` (typically 0xFF) so ECC Flash controllers
// (STM32G0/G4/L4/H7) are never double-programmed within the same page/flash-word.
func packSegmentsIntoPages(segs []flashalgo.Segment, devBase, pageSize uint32, valEmpty byte) ([]alignedPage, error) {
	if pageSize < 16 {
		pageSize = 256
	}
	pageMap := make(map[uint32][]byte)
	var order []uint32
	var totalExpanded uint64

	for _, seg := range segs {
		if uint64(seg.Address)+uint64(len(seg.Data)) > 0x100000000 {
			return nil, fmt.Errorf("固件段地址 0x%08X + %d 字节超出 32 位地址空间", seg.Address, len(seg.Data))
		}
		for i, b := range seg.Data {
			absAddr := seg.Address + uint32(i)
			var pageStart uint32
			if absAddr >= devBase {
				rel := absAddr - devBase
				pageStart = devBase + (rel - (rel % pageSize))
			} else {
				pageStart = absAddr & ^(pageSize - 1)
			}
			pg, exists := pageMap[pageStart]
			if !exists {
				if len(order) >= maxAlignedPages || totalExpanded+uint64(pageSize) > maxExpandedBytes {
					return nil, fmt.Errorf("固件地址过于稀疏，按页 (%d B) 展开后超过安全上限（已达 %d 页 / %d MB），请检查 HEX 文件地址分布",
						pageSize, len(order), totalExpanded/(1024*1024))
				}
				pg = bytes.Repeat([]byte{valEmpty}, int(pageSize))
				pageMap[pageStart] = pg
				order = append(order, pageStart)
				totalExpanded += uint64(pageSize)
			}
			pg[absAddr-pageStart] = b
		}
	}

	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	out := make([]alignedPage, 0, len(order))
	for _, addr := range order {
		pg := pageMap[addr]
		allEmpty := true
		for _, b := range pg {
			if b != valEmpty {
				allEmpty = false
				break
			}
		}
		if !allEmpty {
			out = append(out, alignedPage{addr: addr, data: pg})
		}
	}
	return out, nil
}

func programViaFLM(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	opts FlashOptions,
	ramBase, ramSize uint32,
) (*FlashResult, error) {
	flm := opts.FLM
	algoLabel := opts.AlgoName
	if algoLabel == "" {
		algoLabel = flm.Device.Name
	}

	// Compute safe RAM layout:
	// [Code + RW + zeroed ZI] -> [BKPT 4B] -> [Stack (8B aligned)] -> [Page Buffer (16B aligned)]
	codeAddr := (ramBase + 3) & ^uint32(3)
	staticBase := codeAddr + flm.StaticBaseOffset
	bkptAddr := (codeAddr + flm.CodeSize + 3) & ^uint32(3)
	stackBase := (bkptAddr + 8 + 7) & ^uint32(7)
	stackSize := flm.StackSize
	if stackSize < 512 {
		stackSize = 512
	}
	stackPtr := (stackBase + stackSize) & ^uint32(7)
	bufAddr := (stackPtr + 15) & ^uint32(15)
	ramEnd := ramBase + ramSize
	if bufAddr+64 > ramEnd {
		// Try shrinking stack to 512B for tiny 4KB SRAM MCUs (e.g. STM32F030x4 / PY32F002A)
		stackPtr = (stackBase + 512) & ^uint32(7)
		bufAddr = (stackPtr + 15) & ^uint32(15)
	}
	if bufAddr+64 > ramEnd {
		return nil, fmt.Errorf("目标芯片 SRAM 空间不足以加载该 FLM 算法：需要 >%d 字节，当前配置 RAMSize=%d 字节（可在高级选项调大 SRAM 大小）",
			(bufAddr+256)-ramBase, ramSize)
	}
	layout := ramLayout{
		codeAddr:   codeAddr,
		staticBase: staticBase,
		bkptAddr:   bkptAddr,
		stackPtr:   stackPtr,
		bufAddr:    bufAddr,
		bufSize:    (ramEnd - bufAddr) & ^uint32(15),
	}

	emitProgress(opts.Progress, "load_algo", 20, "正在暂停内核并加载烧录算法 %s 到 SRAM (0x%08X)...", algoLabel, layout.codeAddr)
	if err := swd.ResetHalt(ctx); err != nil {
		return nil, fmt.Errorf("复位暂停目标内核失败: %w", err)
	}
	if err := swd.WriteMemBlock(ctx, layout.codeAddr, flm.Code, 0x00); err != nil {
		return nil, fmt.Errorf("上传 FLM 算法到目标 SRAM 失败: %w", err)
	}
	// Two Thumb BKPT #0 instructions (0xBE00BE00)
	if err := swd.WriteMem32(ctx, layout.bkptAddr, 0xBE00BE00); err != nil {
		return nil, fmt.Errorf("写入 SRAM BKPT 返回跳板失败: %w", err)
	}

	callFn := func(fnOffset, r0, r1, r2, r3 uint32, timeoutMS uint32) (uint32, error) {
		pc := layout.codeAddr + fnOffset
		to := time.Duration(timeoutMS) * time.Millisecond
		if to < 3*time.Second {
			to = 3 * time.Second
		}
		return swd.CallRAMFunction(ctx, pc, layout.bkptAddr, layout.stackPtr, layout.staticBase, r0, r1, r2, r3, to)
	}

	// 1. Erase Phase (fnc = 1)
	if flm.HasInit {
		ret, err := callFn(flm.InitOffset, flm.Device.DevAddr, 8_000_000, 1, 0, 5000)
		if err != nil {
			return nil, fmt.Errorf("FLM Init(Erase) 执行异常: %w", err)
		}
		if ret != 0 {
			return nil, fmt.Errorf("FLM Init(Erase) 返回错误码 %d", ret)
		}
	}

	sectorsErased := 0
	if opts.EraseMode == EraseChip && flm.HasEraseChip {
		emitProgress(opts.Progress, "erase", 28, "正在执行全片擦除 (EraseChip)...")
		to := flm.Device.TimeoutErase * 4
		if to < 20000 {
			to = 20000
		}
		ret, err := callFn(flm.EraseChipOffset, 0, 0, 0, 0, to)
		if err != nil || ret != 0 {
			return nil, fmt.Errorf("FLM 全片擦除失败 (ret=%d, err=%v)", ret, err)
		}
		sectorsErased = 1
	} else {
		if !flm.HasEraseSector {
			if !flm.HasEraseChip {
				return nil, errors.New("FLM 未提供 EraseSector 或 EraseChip 函数")
			}
			emitProgress(opts.Progress, "erase", 28, "算法仅支持全片擦除，正在执行 EraseChip...")
			ret, err := callFn(flm.EraseChipOffset, 0, 0, 0, 0, 25000)
			if err != nil || ret != 0 {
				return nil, fmt.Errorf("FLM EraseChip 失败 (ret=%d, err=%v)", ret, err)
			}
			sectorsErased = 1
		} else {
			sectorSet := make(map[uint32]bool)
			var sectors []uint32
			for _, seg := range opts.Image.Segments {
				if len(seg.Data) == 0 {
					continue
				}
				cur := seg.Address
				end := seg.Address + uint32(len(seg.Data))
				for cur < end {
					secStart, secSz := flm.Device.SectorAt(cur)
					if !sectorSet[secStart] {
						sectorSet[secStart] = true
						sectors = append(sectors, secStart)
					}
					if secSz == 0 {
						secSz = 1024
					}
					next := secStart + secSz
					if next <= cur {
						break
					}
					cur = next
				}
			}
			sort.Slice(sectors, func(i, j int) bool { return sectors[i] < sectors[j] })
			for i, secAddr := range sectors {
				pct := 24 + (i*18)/maxInt(len(sectors), 1)
				emitProgress(opts.Progress, "erase", pct, "正在擦除扇区 (%d/%d): 0x%08X ...", i+1, len(sectors), secAddr)
				ret, err := callFn(flm.EraseSectorOffset, secAddr, 0, 0, 0, flm.Device.TimeoutErase+3000)
				if err != nil || ret != 0 {
					return nil, fmt.Errorf("擦除扇区 0x%08X 失败 (ret=%d, err=%v)", secAddr, ret, err)
				}
				sectorsErased++
			}
		}
	}
	if flm.HasUnInit {
		_, _ = callFn(flm.UnInitOffset, 1, 0, 0, 0, 3000)
	}

	// 2. Program Phase (fnc = 2)
	if flm.HasInit {
		ret, err := callFn(flm.InitOffset, flm.Device.DevAddr, 8_000_000, 2, 0, 5000)
		if err != nil || ret != 0 {
			return nil, fmt.Errorf("FLM Init(Program) 失败 (ret=%d, err=%v)", ret, err)
		}
	}

	pageSize := flm.Device.PageSize
	if pageSize == 0 {
		pageSize = 256
	}
	if pageSize > layout.bufSize {
		pageSize = layout.bufSize & ^uint32(15)
	}
	pages, perr := packSegmentsIntoPages(opts.Image.Segments, flm.Device.DevAddr, pageSize, flm.Device.ValEmpty)
	if perr != nil {
		if flm.HasUnInit {
			_, _ = callFn(flm.UnInitOffset, 2, 0, 0, 0, 3000)
		}
		return nil, perr
	}

	// Coalesce multiple consecutive pages into larger RAM buffer chunks if bufSize >= 2*pageSize and FLM pageSize allows?
	// Note: Per ARM FlashOS.h spec, ProgramPage(adr, sz, buf) expects `sz <= szPage` (many vendor FLMs hardcode a loop of `szPage` or clamp `sz`!).
	// So we ALWAYS pass `sz = pageSize` per `ProgramPage` call for 100% vendor compatibility!
	for i, pg := range pages {
		pct := 42 + ((i+1)*36)/maxInt(len(pages), 1)
		if i == 0 || i == len(pages)-1 || i%4 == 0 {
			emitProgress(opts.Progress, "program", pct, "正在烧录页 (%d/%d): 0x%08X (%d B) ...", i+1, len(pages), pg.addr, len(pg.data))
		}
		if err := swd.WriteMemBlock(ctx, layout.bufAddr, pg.data, flm.Device.ValEmpty); err != nil {
			return nil, fmt.Errorf("写入 SRAM 页缓冲 (0x%08X) 失败: %w", pg.addr, err)
		}
		ret, err := callFn(flm.ProgramPageOffset, pg.addr, uint32(len(pg.data)), layout.bufAddr, 0, flm.Device.TimeoutProg+3000)
		if err != nil || ret != 0 {
			return nil, fmt.Errorf("FLM ProgramPage(0x%08X, %d) 失败 (ret=%d, err=%v)", pg.addr, len(pg.data), ret, err)
		}
	}
	if flm.HasUnInit {
		_, _ = callFn(flm.UnInitOffset, 2, 0, 0, 0, 3000)
	}

	// 3. Verify Phase
	verified := false
	if opts.Verify {
		if err := verifyFirmwareSegments(ctx, swd, opts.Image, flm, &layout, callFn, opts.Progress); err != nil {
			return nil, err
		}
		verified = true
	}

	return &FlashResult{
		Chip:          chip,
		AlgorithmUsed: algoLabel,
		BytesWritten:  opts.Image.TotalBytes,
		PagesWritten:  len(pages),
		SectorsErased: sectorsErased,
		Verified:      verified,
	}, nil
}

func verifyFirmwareSegments(
	ctx context.Context,
	swd *dap.Client,
	img *flashalgo.FirmwareImage,
	flm *flashalgo.ParsedFLM,
	layout *ramLayout,
	callFn func(fnOffset, r0, r1, r2, r3, timeoutMS uint32) (uint32, error),
	progress func(ProgressEvent),
) error {
	total := maxInt(img.TotalBytes, 1)
	checked := 0
	for _, seg := range img.Segments {
		if len(seg.Data) == 0 {
			continue
		}
		alignedStart := seg.Address & ^uint32(3)
		leadPad := int(seg.Address - alignedStart)
		readLen := ((leadPad + len(seg.Data) + 3) / 4) * 4

		// Read in 4 KiB windows for smooth progress feedback
		const window = 4096
		for off := 0; off < readLen; off += window {
			chunkLen := readLen - off
			if chunkLen > window {
				chunkLen = window
			}
			pct := 78 + (checked*15)/total
			emitProgress(progress, "verify", pct, "正在回读校验 0x%08X (%d/%d B) ...", alignedStart+uint32(off), checked, img.TotalBytes)

			got, rerr := swd.ReadMemBlock(ctx, alignedStart+uint32(off), chunkLen)
			if rerr != nil {
				swd.ClearStickyErrors(ctx)
				// Fallback to FLM Verify() function for non-memory-mapped external QSPI flashes
				if flm != nil && flm.HasVerify && layout != nil && callFn != nil {
					return verifyViaFLMFunc(flm, img, layout, swd, ctx, callFn, progress)
				}
				return fmt.Errorf("回读校验地址 0x%08X 失败: %w", alignedStart+uint32(off), rerr)
			}

			gotStart := 0
			segStart := off - leadPad
			if segStart < 0 {
				gotStart = -segStart
				segStart = 0
			}
			cmpLen := chunkLen - gotStart
			if segStart+cmpLen > len(seg.Data) {
				cmpLen = len(seg.Data) - segStart
			}
			if cmpLen > 0 {
				gotSlice := got[gotStart : gotStart+cmpLen]
				expSlice := seg.Data[segStart : segStart+cmpLen]
				// Noise on the probe's SWD wires can corrupt a read without tripping the parity
				// bit, so a mismatch only counts once a second read shows it too.
				if !bytes.Equal(gotSlice, expSlice) {
					if again, err := swd.ReadMemBlock(ctx, alignedStart+uint32(off), chunkLen); err == nil {
						gotSlice = again[gotStart : gotStart+cmpLen]
					}
				}
				if !bytes.Equal(gotSlice, expSlice) {
					for i := 0; i < cmpLen; i++ {
						if gotSlice[i] != expSlice[i] {
							badAddr := seg.Address + uint32(segStart+i)
							return fmt.Errorf("固件校验不匹配 @ 0x%08X：期望 0x%02X，实际读回 0x%02X", badAddr, expSlice[i], gotSlice[i])
						}
					}
				}
				checked += cmpLen
			}
		}
	}
	emitProgress(progress, "verify", 93, "全部 %d 字节回读校验一致！", img.TotalBytes)
	return nil
}

func verifyViaFLMFunc(
	flm *flashalgo.ParsedFLM,
	img *flashalgo.FirmwareImage,
	layout *ramLayout,
	swd *dap.Client,
	ctx context.Context,
	callFn func(fnOffset, r0, r1, r2, r3, timeoutMS uint32) (uint32, error),
	progress func(ProgressEvent),
) error {
	if flm.HasInit {
		if ret, err := callFn(flm.InitOffset, flm.Device.DevAddr, 8_000_000, 3, 0, 5000); err != nil || ret != 0 {
			return fmt.Errorf("FLM Init(Verify) 失败 (ret=%d, err=%v)", ret, err)
		}
	}
	defer func() {
		if flm.HasUnInit {
			_, _ = callFn(flm.UnInitOffset, 3, 0, 0, 0, 3000)
		}
	}()
	step := int(layout.bufSize & ^uint32(15))
	if step <= 0 {
		step = 256
	}
	for _, seg := range img.Segments {
		for off := 0; off < len(seg.Data); off += step {
			end := off + step
			if end > len(seg.Data) {
				end = len(seg.Data)
			}
			chunk := seg.Data[off:end]
			addr := seg.Address + uint32(off)
			emitProgress(progress, "verify", 85, "正在通过 FLM Verify 校验 0x%08X ...", addr)
			if err := swd.WriteMemBlock(ctx, layout.bufAddr, chunk, flm.Device.ValEmpty); err != nil {
				return err
			}
			// ARM FlashOS Verify(adr, sz, buf) returns `adr + sz` on success, or failing address on mismatch!
			ret, err := callFn(flm.VerifyOffset, addr, uint32(len(chunk)), layout.bufAddr, 0, 5000)
			if err != nil {
				return err
			}
			if ret != addr+uint32(len(chunk)) {
				return fmt.Errorf("FLM Verify 校验失败 @ 0x%08X", ret)
			}
		}
	}
	return nil
}

// programBuiltInDirect provides zero-FLM direct register programming for classic STM32F0/F1/GD32F1/CH32F1/APM32F1 & STM32G0.
func programBuiltInDirect(
	ctx context.Context,
	swd *dap.Client,
	chip dap.TargetChipInfo,
	opts FlashOptions,
) (*FlashResult, error) {
	switch chip.OBKind {
	case dap.OBKindSTM32F1:
		return programDirectSTM32F1(ctx, swd, chip, opts)
	case dap.OBKindSTM32G0:
		return programDirectSTM32G0(ctx, swd, chip, opts)
	default:
		return nil, fmt.Errorf("芯片 %s 需要使用对应的 .FLM 烧录算法：请在下方「芯片算法库」一键拉取 %s 系列算法包后再试", chip.Name, chip.Family)
	}
}

func programDirectSTM32F1(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, opts FlashOptions) (*FlashResult, error) {
	const (
		fBase = 0x40022000
		fKeyr = fBase + 0x04
		fSr   = fBase + 0x0C
		fCr   = fBase + 0x10
		fAr   = fBase + 0x14

		crPG   = 1 << 0
		crPER  = 1 << 1
		crMER  = 1 << 2
		crSTRT = 1 << 6
		crLOCK = 1 << 7
		srBSY  = 1 << 0
		srErrs = (1 << 2) | (1 << 4)
		srEOP  = 1 << 5
	)

	pageSize := uint32(1024)
	if chip.DevID == 0x414 || chip.DevID == 0x418 || chip.DevID == 0x430 || chip.DevID == 0x448 || chip.DevID == 0x442 || chip.FlashSizeKB >= 256 {
		pageSize = 2048
	}

	if err := swd.ResetHalt(ctx); err != nil {
		return nil, err
	}
	waitFlash := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "STM32F1 Flash", fSr, srBSY, srErrs, srErrs|srEOP, srEOP, timeout)
	}

	// Unlock Flash
	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return nil, err
	}
	if (cr & crLOCK) != 0 {
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return nil, err
		}
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return nil, err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return nil, err
		}
		if (cr & crLOCK) != 0 {
			return nil, errors.New("解锁 STM32 Flash 控制器失败")
		}
	}
	defer func() {
		c, _ := swd.ReadMem32(context.Background(), fCr)
		_ = swd.WriteMem32(context.Background(), fCr, c|crLOCK)
	}()
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|srEOP); err != nil {
		return nil, err
	}

	pages, perr := packSegmentsIntoPages(opts.Image.Segments, 0x08000000, pageSize, 0xFF)
	if perr != nil {
		return nil, perr
	}
	sectorsErased := 0
	if opts.EraseMode == EraseChip {
		emitProgress(opts.Progress, "erase", 25, "正在执行内置驱动全片擦除...")
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, crMER); err != nil {
			return nil, err
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, crMER|crSTRT); err != nil {
			return nil, err
		}
		if err := waitFlash(15 * time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCr, 0)
			return nil, err
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
			return nil, err
		}
		sectorsErased = 1
	} else {
		for i, pg := range pages {
			pct := 22 + (i*20)/maxInt(len(pages), 1)
			emitProgress(opts.Progress, "erase", pct, "正在擦除页 (%d/%d): 0x%08X ...", i+1, len(pages), pg.addr)
			if err := writeReg(ctx, swd, "FLASH_CR", fCr, crPER); err != nil {
				return nil, err
			}
			if err := writeReg(ctx, swd, "FLASH_AR", fAr, pg.addr); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := writeReg(ctx, swd, "FLASH_CR", fCr, crPER|crSTRT); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := waitFlash(5 * time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
				return nil, err
			}
			sectorsErased++
		}
	}

	for i, pg := range pages {
		pct := 42 + ((i+1)*36)/maxInt(len(pages), 1)
		emitProgress(opts.Progress, "program", pct, "正在内置驱动烧录页 (%d/%d): 0x%08X ...", i+1, len(pages), pg.addr)
		// Enable PG once per page (instead of per halfword) to cut SWD traffic ~33%.
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, crPG); err != nil {
			return nil, err
		}
		for off := 0; off < len(pg.data); off += 2 {
			hw := binary.LittleEndian.Uint16(pg.data[off : off+2])
			if hw == 0xFFFF {
				continue
			}
			if err := swd.WriteMem16(ctx, pg.addr+uint32(off), hw); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := waitFlash(2 * time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
			return nil, err
		}
	}

	verified := false
	if opts.Verify {
		if err := verifyFirmwareSegments(ctx, swd, opts.Image, nil, nil, nil, opts.Progress); err != nil {
			return nil, err
		}
		verified = true
	}
	return &FlashResult{
		Chip:          chip,
		AlgorithmUsed: fmt.Sprintf("内置直写驱动 (%s, %dB/页)", chip.Family, pageSize),
		BytesWritten:  opts.Image.TotalBytes,
		PagesWritten:  len(pages),
		SectorsErased: sectorsErased,
		Verified:      verified,
	}, nil
}

func programDirectSTM32G0(ctx context.Context, swd *dap.Client, chip dap.TargetChipInfo, opts FlashOptions) (*FlashResult, error) {
	const (
		fBase  = 0x40022000
		fKeyr  = fBase + 0x08
		fSr    = fBase + 0x10
		fCr    = fBase + 0x14
		fOptr  = fBase + 0x20
		pageSz = 2048
		crPG   = 1 << 0
		crPER  = 1 << 1
		crMER1 = 1 << 2
		crBKER = 1 << 13
		crMER2 = 1 << 15
		crSTRT = 1 << 16
		crLOCK = 1 << 31
		srBSY1 = 1 << 16
		srBSY2 = 1 << 17
		srErrs = 0x0000C3FA
	)
	if err := swd.ResetHalt(ctx); err != nil {
		return nil, err
	}

	optr, _ := swd.ReadMem32(ctx, fOptr)
	geo := g0g4BankGeometry(chip, optr)
	dualBank, bank1Pages := geo.dualBank, geo.pagesPerBank
	// Without a size reading, only the hardware page field bounds the erasable range.
	pageLimit := bank1Pages
	if chip.FlashSizeKB == 0 {
		pageLimit = max(pageLimit, geo.fieldMask+1)
	}
	bsyMask := uint32(srBSY1)
	if dualBank {
		bsyMask |= srBSY2
	}

	waitFlash := func(timeout time.Duration) error {
		return waitFlashStatus(ctx, swd, "STM32G0 Flash", fSr, bsyMask, srErrs, srErrs|1, 1, timeout)
	}

	cr, err := swd.ReadMem32(ctx, fCr)
	if err != nil {
		return nil, err
	}
	if (cr & crLOCK) != 0 {
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0x45670123); err != nil {
			return nil, err
		}
		if err := writeReg(ctx, swd, "FLASH_KEYR", fKeyr, 0xCDEF89AB); err != nil {
			return nil, err
		}
		cr, err = swd.ReadMem32(ctx, fCr)
		if err != nil {
			return nil, err
		}
		if (cr & crLOCK) != 0 {
			return nil, errors.New("解锁 STM32G0 Flash 失败")
		}
	}
	defer func() { _ = swd.WriteMem32(context.Background(), fCr, crLOCK) }()
	if err := writeReg(ctx, swd, "FLASH_SR", fSr, srErrs|1); err != nil {
		return nil, err
	}

	pages, perr := packSegmentsIntoPages(opts.Image.Segments, 0x08000000, pageSz, 0xFF)
	if perr != nil {
		return nil, perr
	}
	sectorsErased := 0
	if opts.EraseMode == EraseChip {
		merFlags := uint32(crMER1)
		if dualBank {
			merFlags |= crMER2
			emitProgress(opts.Progress, "erase", 25, "正在执行 STM32G0 双 Bank 全片擦除 (MER1+MER2)...")
		} else {
			emitProgress(opts.Progress, "erase", 25, "正在执行 STM32G0 全片擦除...")
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, merFlags|crSTRT); err != nil {
			return nil, err
		}
		if err := waitFlash(20 * time.Second); err != nil {
			_ = swd.WriteMem32(context.Background(), fCr, 0)
			return nil, err
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
			return nil, err
		}
		sectorsErased = 1
	} else {
		for i, pg := range pages {
			if pg.addr < 0x08000000 {
				return nil, fmt.Errorf("STM32G0 页地址 0x%08X 低于主 Flash 起始地址 0x08000000", pg.addr)
			}
			pnb := (pg.addr - 0x08000000) / pageSz
			bankFlag := uint32(0)
			regPnb := pnb
			bankLabel := "Bank 1"
			if dualBank && pnb >= bank1Pages {
				// RM0444 dual-bank G0B1/G0C1: BKER=1 selects Bank 2 with a Bank-relative PNB.
				bankFlag = crBKER
				regPnb = pnb - bank1Pages
				bankLabel = "Bank 2"
			}
			if regPnb >= pageLimit {
				return nil, fmt.Errorf("STM32G0 页号 %d (0x%08X) 超出当前 Bank 可擦除范围", pnb, pg.addr)
			}
			pct := 22 + (i*20)/maxInt(len(pages), 1)
			emitProgress(opts.Progress, "erase", pct, "正在擦除 STM32G0 %s 页 %d (0x%08X) ...", bankLabel, regPnb, pg.addr)
			if err := writeReg(ctx, swd, "FLASH_CR", fCr, crPER|bankFlag|((regPnb&0x3FF)<<3)|crSTRT); err != nil {
				return nil, err
			}
			if err := waitFlash(5 * time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
				return nil, err
			}
			sectorsErased++
		}
	}

	for i, pg := range pages {
		pct := 42 + ((i+1)*36)/maxInt(len(pages), 1)
		emitProgress(opts.Progress, "program", pct, "正在双字烧录 STM32G0 页 (%d/%d): 0x%08X ...", i+1, len(pages), pg.addr)
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, crPG); err != nil {
			return nil, err
		}
		for off := 0; off < len(pg.data); off += 8 {
			lo := binary.LittleEndian.Uint32(pg.data[off : off+4])
			hi := binary.LittleEndian.Uint32(pg.data[off+4 : off+8])
			if lo == 0xFFFFFFFF && hi == 0xFFFFFFFF {
				continue
			}
			if err := swd.WriteMem32(ctx, pg.addr+uint32(off), lo); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := swd.WriteMem32(ctx, pg.addr+uint32(off)+4, hi); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
			if err := waitFlash(2 * time.Second); err != nil {
				_ = swd.WriteMem32(context.Background(), fCr, 0)
				return nil, err
			}
		}
		if err := writeReg(ctx, swd, "FLASH_CR", fCr, 0); err != nil {
			return nil, err
		}
	}

	verified := false
	if opts.Verify {
		if err := verifyFirmwareSegments(ctx, swd, opts.Image, nil, nil, nil, opts.Progress); err != nil {
			return nil, err
		}
		verified = true
	}
	algoLabel := "内置直写驱动 (STM32G0 64-bit DoubleWord, 2048B/页)"
	if chip.Family == "STM32C0" {
		algoLabel = "内置直写驱动 (STM32C0 64-bit DoubleWord, 2048B/页)"
	}
	return &FlashResult{
		Chip:          chip,
		AlgorithmUsed: algoLabel,
		BytesWritten:  opts.Image.TotalBytes,
		PagesWritten:  len(pages),
		SectorsErased: sectorsErased,
		Verified:      verified,
	}, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
