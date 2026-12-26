package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flasher"
)

type cliFlashFlags struct {
	USB           string
	ListUSB       bool
	ProbeTarget   bool
	Chip          string
	ListChips     bool
	FlashFile     string
	ReadHexOut    string
	ReadAddr      string
	ReadSize      uint
	BinBaseAddr   string
	FLMSelector   string
	PullAlgo      string
	PullFilter    string
	ListAlgos     bool
	ScanKeilAlgos bool
	EraseMode     string
	Verify        bool
	ResetAfter    bool
	AutoUnlock    bool
	RDP           string
	WRP           string
	SWDClockHz    uint
	RAMBase       string
	RAMSize       uint
	AlgoDir       string
	Yes           bool

	// Remote connection flags shared with bridge mode
	Tailcat        bool
	Invite         string
	PairKeyStdin   bool
	DerpHost       string
	DerpPort       uint
	StunPort       uint
	VerifyCert     bool
	AllowRelay     bool
	GatewayPortmap bool
	LANHost        string
	Discover       bool
	Port           uint
}

func (f cliFlashFlags) isActionRequested() bool {
	return f.ListUSB ||
		f.ListChips ||
		f.ListAlgos ||
		f.ScanKeilAlgos ||
		strings.TrimSpace(f.PullAlgo) != "" ||
		f.ProbeTarget ||
		strings.TrimSpace(f.ReadHexOut) != "" ||
		strings.TrimSpace(f.FlashFile) != "" ||
		(strings.TrimSpace(f.Chip) != "" && !f.Tailcat && !f.Discover && strings.TrimSpace(f.LANHost) == "") ||
		(strings.TrimSpace(f.RDP) != "" && !strings.EqualFold(strings.TrimSpace(f.RDP), "keep")) ||
		(strings.TrimSpace(f.WRP) != "" && !strings.EqualFold(strings.TrimSpace(f.WRP), "keep"))
}

func runCLIFlashTools(ctx context.Context, f cliFlashFlags, logf func(string, ...any)) error {
	store, err := flashalgo.NewAlgoStore(f.AlgoDir)
	if err != nil {
		return fmt.Errorf("初始化本地烧录算法库失败: %w", err)
	}

	if f.ListUSB {
		probes, err := dap.ListUSBProbes()
		if err != nil {
			return err
		}
		if len(probes) == 0 {
			fmt.Println("未检测到本地 USB CMSIS-DAP 探针。")
		} else {
			fmt.Printf("检测到 %d 个本地 USB CMSIS-DAP 探针:\n", len(probes))
			for i, p := range probes {
				fmt.Printf("  [%d] %s | Serial=%s | Packet=%dB×%d\n", i+1, p.Label, p.Serial, p.PacketSize, p.PacketCount)
			}
		}
	}

	if f.ListChips {
		chips := flashalgo.CuratedChipCatalog()
		fmt.Printf("内置芯片目录共 %d 款常见型号:\n", len(chips))
		for _, c := range chips {
			direct := "需 .FLM (缺则自动联网拉取)"
			if c.HasBuiltinDirect {
				direct = "支持内置直驱"
			}
			fmt.Printf("  - %-14s | %-38s | Base=0x%08X %4dKB | %s\n",
				c.ID, c.Name, c.FlashBase, c.FlashSizeKB, direct)
		}
	}

	if f.ScanKeilAlgos {
		imported, err := store.ScanLocalKeilAndArmPacks()
		if err != nil {
			return err
		}
		logf("已从本机 Keil / Arm Packs 导入 %d 个 .FLM 算法到 %s", len(imported), store.Dir())
	}

	if strings.TrimSpace(f.PullAlgo) != "" {
		pulled, err := store.PullOnline(ctx, f.PullAlgo, f.PullFilter, func(msg string) {
			logf("[Algo] %s", msg)
		})
		if err != nil {
			return err
		}
		for _, a := range pulled {
			tag := "Flash"
			if a.IsOptionByte {
				tag = "OptionBytes"
			}
			fmt.Printf("  + [%s] %-28s | %-34s | Base=0x%08X Size=%dKB\n",
				tag, a.FileName, a.DeviceName, a.FlashBase, a.FlashSize/1024)
		}
	}

	if f.ListAlgos {
		list := store.List()
		fmt.Printf("本地算法库 (%s) 共 %d 个算法:\n", store.Dir(), len(list))
		for _, a := range list {
			tag := "Flash"
			if a.IsOptionByte {
				tag = "OPT  "
			}
			fmt.Printf("  - [%s] %-28s | %-34s | 0x%08X (%d KB) | RAM=0x%08X (%d KB)\n",
				tag, a.FileName, a.DeviceName, a.FlashBase, a.FlashSize/1024, a.RAMStart, a.RAMSize/1024)
		}
	}

	needTarget := f.ProbeTarget ||
		strings.TrimSpace(f.FlashFile) != "" ||
		strings.TrimSpace(f.ReadHexOut) != "" ||
		(strings.TrimSpace(f.RDP) != "" && !strings.EqualFold(f.RDP, "keep")) ||
		(strings.TrimSpace(f.WRP) != "" && !strings.EqualFold(f.WRP, "keep"))

	// If user only passed -chip <model> without flashing/reading, resolve & prepare its algorithm locally!
	if !needTarget && strings.TrimSpace(f.Chip) != "" {
		preset, ok := lookupOrCustomChip(f.Chip)
		if !ok {
			clean := strings.ToUpper(strings.TrimSpace(f.Chip))
			preset = flashalgo.ChipPreset{
				ID: clean, Name: clean, Series: clean, FlashBase: 0x08000000, FlashSizeKB: 128,
				RAMBase: 0x20000000, RAMSize: 16 * 1024, AlgoKeywords: []string{clean},
			}
		}
		rsl, rerr := flashalgo.ResolveAlgorithmForChip(ctx, store, preset, true, func(msg string) {
			logf("[Chip] %s", msg)
		})
		if rerr != nil {
			return rerr
		}
		logf("芯片 %s 算法解析结果: %s", preset.Name, rsl.Message)
		return nil
	}
	if !needTarget {
		return nil
	}

	protPatch, err := flasher.ParseProtectionStrings(f.RDP, f.WRP)
	if err != nil {
		return err
	}
	hasProtPatch := protPatch.RDP != flasher.RDPModeKeep || protPatch.WRP != flasher.WRPModeKeep

	// Confirm destructive CLI operations (full chip erase or RDP Level 1 -> 0 unlock) unless -yes is passed.
	var destructiveReasons []string
	if strings.TrimSpace(f.FlashFile) != "" && strings.EqualFold(strings.TrimSpace(f.EraseMode), "chip") {
		destructiveReasons = append(destructiveReasons, "全片擦除 (-erase chip)")
	}
	if protPatch.RDP == flasher.RDPModeLevel0 {
		destructiveReasons = append(destructiveReasons, "解除读保护至 Level 0（若芯片已锁定将触发硬件全片擦除）")
	}
	if len(destructiveReasons) > 0 && !f.Yes {
		if err := confirmCLIDestructiveAction(strings.Join(destructiveReasons, "、")); err != nil {
			return err
		}
	}

	var chipOv *dap.TargetChipInfo
	if p, ok := lookupOrCustomChip(f.Chip); ok {
		chipOv = flasher.ChipPresetToTargetOverride(p)
	}

	tr, err := openCLIDAPTransport(ctx, f, logf)
	if err != nil {
		return err
	}
	defer tr.Close()

	swd := dap.NewClient(tr)
	clk := uint32(f.SWDClockHz)
	if clk == 0 {
		clk = 2_000_000
	}
	if _, err := swd.ConnectSWD(ctx, clk); err != nil {
		return err
	}
	defer swd.Disconnect(context.Background())
	if strings.TrimSpace(f.FlashFile) == "" && !hasProtPatch {
		defer swd.PreserveRunState(ctx)()
	}

	chip, err := swd.IdentifyTarget(ctx)
	if err != nil {
		return err
	}
	if chipOv != nil {
		if chip.OBKind == dap.OBKindNone {
			chip.OBKind = chipOv.OBKind
		}
		if chip.FlashSizeKB == 0 && chipOv.FlashSizeKB > 0 {
			chip.FlashSizeKB = chipOv.FlashSizeKB
		}
		if (chip.Family == "" || chip.Family == "Cortex-M") && chipOv.Family != "" {
			chip.Family = chipOv.Family
			chip.Name = chipOv.Name
			chip.Vendor = chipOv.Vendor
		}
		if len(chip.AlgoKeywords) == 0 {
			chip.AlgoKeywords = chipOv.AlgoKeywords
		}
	}
	logf("目标芯片: %s | 内核: %s | DPIDR=0x%08X | DEV_ID=0x%03X", chip.Name, chip.CoreName, chip.DPIDR, chip.DevID)

	if f.ProbeTarget {
		st, serr := flasher.ReadProtection(ctx, swd, chip)
		if serr != nil {
			logf("读取选项字节状态警告: %v", serr)
		} else {
			logf("读保护状态: %s", st.RDPText)
			logf("写保护状态: %s", st.WRPText)
			if st.Notice != "" {
				logf("提示: %s", st.Notice)
			}
		}
	}

	if strings.TrimSpace(f.ReadHexOut) != "" {
		var startAddr uint32
		if s := strings.TrimSpace(f.ReadAddr); s != "" {
			v, perr := strconv.ParseUint(s, 0, 32)
			if perr != nil {
				return fmt.Errorf("无效的 -read-addr 地址 %q: %w", f.ReadAddr, perr)
			}
			startAddr = uint32(v)
		}
		lastPct := -10
		readRes, rerr := flasher.ReadTargetFlash(ctx, swd, flasher.ReadOptions{
			StartAddress: startAddr,
			StartSet:     strings.TrimSpace(f.ReadAddr) != "",
			Length:       uint32(f.ReadSize),
			ChipOverride: chipOv,
			Progress: func(ev flasher.ProgressEvent) {
				if ev.Stage == "done" || ev.Percent-lastPct >= 10 {
					lastPct = ev.Percent
					logf("[%3d%%] %s", ev.Percent, ev.Message)
				}
			},
		})
		if rerr != nil {
			return rerr
		}
		outPath := strings.TrimSpace(f.ReadHexOut)
		if strings.HasSuffix(strings.ToLower(outPath), ".bin") {
			if err := os.WriteFile(outPath, readRes.Image.RawBytes(), 0o644); err != nil {
				return err
			}
		} else {
			if err := os.WriteFile(outPath, []byte(flashalgo.EncodeIntelHex(readRes.Image)), 0o644); err != nil {
				return err
			}
		}
		logf("已保存目标 Flash 到 %s (%d 字节, CRC32=0x%08X)", outPath, readRes.Image.TotalBytes, readRes.CRC32)
	}

	if strings.TrimSpace(f.FlashFile) != "" {
		binAddr := flashalgo.DefaultBinBaseAddr
		if strings.TrimSpace(f.BinBaseAddr) != "" {
			v, perr := strconv.ParseUint(strings.TrimSpace(f.BinBaseAddr), 0, 32)
			if perr != nil {
				return fmt.Errorf("无效的 -bin-addr 地址 %q: %w", f.BinBaseAddr, perr)
			}
			binAddr = uint32(v)
		} else if chipOv != nil {
			binAddr = chipOv.FlashBase
		}
		img, perr := flashalgo.ParseFirmwareFile(f.FlashFile, binAddr)
		if perr != nil {
			return fmt.Errorf("解析固件文件失败: %w", perr)
		}
		logf("固件解析成功: %s (%s, %d 段, 共 %d 字节, 范围 0x%08X..0x%08X)",
			img.FileName, strings.ToUpper(img.Format), len(img.Segments), img.TotalBytes, img.LowestAddress, img.HighestAddress)

		var parsedFLM *flashalgo.ParsedFLM
		var algoLabel string
		var ramBase uint32
		var ramSize uint32 = uint32(f.RAMSize)
		if strings.TrimSpace(f.RAMBase) != "" {
			if v, e := strconv.ParseUint(strings.TrimSpace(f.RAMBase), 0, 32); e == nil {
				ramBase = uint32(v)
			}
		}

		sel := strings.TrimSpace(f.FLMSelector)
		if sel != "" {
			if st, serr := os.Stat(sel); serr == nil && !st.IsDir() {
				pf, ferr := flashalgo.ParseFLMFile(sel)
				if ferr != nil {
					return ferr
				}
				parsedFLM = pf
				algoLabel = sel
			} else if ca, ok := store.Get(sel); ok {
				pf, ferr := flashalgo.ParseFLMFile(ca.LocalPath)
				if ferr != nil {
					return ferr
				}
				parsedFLM = pf
				algoLabel = ca.FileName
				if ramBase == 0 {
					ramBase = ca.RAMStart
				}
				if ramSize == 0 {
					ramSize = ca.RAMSize
				}
			} else {
				return fmt.Errorf("未找到指定的 .FLM 算法 %q（支持本地文件路径或 -list-algos 中的名称）", sel)
			}
		} else {
			// Auto-resolution priority: Local cached .FLM -> Built-in direct -> Online Auto-Pull .FLM!
			var preset *flashalgo.ChipPreset
			if p, ok := lookupOrCustomChip(f.Chip); ok {
				preset = &p
			} else if mp := flashalgo.MatchChipFromProbe(chip.Family, chip.Name, chip.FlashSizeKB); mp != nil {
				preset = mp
			}
			if preset != nil {
				rsl, rerr := flashalgo.ResolveAlgorithmForChip(ctx, store, *preset, true, func(msg string) {
					logf("[Algo] %s", msg)
				})
				if rerr != nil {
					logf("自动匹配算法失败: %v", rerr)
				} else {
					logf("芯片算法自动匹配: %s", rsl.Message)
					if rsl.Algo != nil {
						if pf, ferr := flashalgo.ParseFLMFile(rsl.Algo.LocalPath); ferr == nil {
							parsedFLM = pf
							algoLabel = rsl.Algo.FileName
							if ramBase == 0 {
								ramBase = rsl.Algo.RAMStart
							}
							if ramSize == 0 {
								ramSize = rsl.Algo.RAMSize
							}
						}
					}
				}
			} else if best := store.MatchBest(chip.AlgoKeywords, chip.FlashBase, img.HighestAddress-img.LowestAddress); best != nil {
				if pf, ferr := flashalgo.ParseFLMFile(best.LocalPath); ferr == nil {
					parsedFLM = pf
					algoLabel = best.FileName
					if ramBase == 0 {
						ramBase = best.RAMStart
					}
					if ramSize == 0 {
						ramSize = best.RAMSize
					}
					logf("已自动匹配本地烧录算法: %s (%s)", best.FileName, best.DeviceName)
				}
			}
		}

		em := flasher.EraseSector
		if strings.EqualFold(strings.TrimSpace(f.EraseMode), "chip") {
			em = flasher.EraseChip
		}
		var postProt *flasher.ProtectionPatch
		if hasProtPatch {
			postProt = &protPatch
		}

		var confirmUnlock func(*flasher.ProtectionStatus) error
		if !f.Yes && protPatch.RDP != flasher.RDPModeLevel0 {
			confirmUnlock = func(st *flasher.ProtectionStatus) error {
				return confirmCLIDestructiveAction("自动解除读保护（当前 " + st.RDPText + "），将擦除整片 Flash")
			}
		}

		lastPct := -10
		res, ferr := flasher.ExecuteFlash(ctx, swd, flasher.FlashOptions{
			Image:            img,
			FLM:              parsedFLM,
			AlgoName:         algoLabel,
			ChipOverride:     chipOv,
			RAMBase:          ramBase,
			RAMSize:          ramSize,
			EraseMode:        em,
			Verify:           f.Verify,
			ResetAfter:       f.ResetAfter,
			AutoUnlockBefore: f.AutoUnlock,
			PostProtection:   postProt,
			ConfirmRDPUnlock: confirmUnlock,
			Progress: func(ev flasher.ProgressEvent) {
				if ev.Stage == "done" || ev.Percent-lastPct >= 8 || ev.Stage != "program" {
					lastPct = ev.Percent
					logf("[%3d%%] %s", ev.Percent, ev.Message)
				}
			},
		})
		if ferr != nil {
			return ferr
		}
		logf("HEX 烧录成功: 算法=%s 字节=%d 页数=%d 校验=%v 耗时=%dms",
			res.AlgorithmUsed, res.BytesWritten, res.PagesWritten, res.Verified, res.ElapsedMS)
		if res.PostProtection != nil {
			logProtectionResult(res.PostProtection, logf)
		}
		return nil
	}

	// Standalone Read/Write protection update (without flashing a firmware file)
	if hasProtPatch {
		logf("正在设置目标芯片读/写保护...")
		st, perr := flasher.ApplyProtection(ctx, swd, chip, protPatch, nil)
		if perr != nil {
			return perr
		}
		logProtectionResult(st, logf)
	}
	return nil
}

func logProtectionResult(st *flasher.ProtectionStatus, logf func(string, ...any)) {
	logf("保护设置完成 -> 读保护: %s | 写保护: %s", st.RDPText, st.WRPText)
	if st.Mismatch != "" {
		logf("警告: 读回结果与请求不一致: %s", st.Mismatch)
	}
	if st.Notice != "" {
		logf("提示: %s", st.Notice)
	}
}

// lookupOrCustomChip resolves a listed preset, or an unlisted STM32 part number.
func lookupOrCustomChip(chipID string) (flashalgo.ChipPreset, bool) {
	if c, ok := flashalgo.LookupChip(chipID); ok {
		return c, true
	}
	return flashalgo.CustomChipPreset(chipID)
}

func openCLIDAPTransport(ctx context.Context, f cliFlashFlags, logf func(string, ...any)) (dap.Transport, error) {
	hasRemoteFlag := f.Tailcat || f.PairKeyStdin || strings.TrimSpace(f.Invite) != "" ||
		f.Discover || strings.TrimSpace(f.LANHost) != ""
	usbSel := strings.TrimSpace(f.USB)

	if usbSel != "" || !hasRemoteFlag {
		if usbSel == "" {
			usbSel = "auto"
		}
		tr, err := dap.OpenUSBProbe(ctx, usbSel)
		if err != nil {
			return nil, err
		}
		p := tr.ProbeInfo()
		logf("已打开 USB 探针: %s (包长=%dB, 流水线=%d)", p.Label, p.PacketSize, p.PacketCount)
		return tr, nil
	}

	rcfg := dap.RemoteConfig{
		AllowRelay:     f.AllowRelay,
		GatewayPortmap: f.GatewayPortmap,
		Port:           uint16(f.Port),
		PacketSize:     1088,
		PacketCount:    16,
	}
	switch {
	case f.Tailcat || f.PairKeyStdin || strings.TrimSpace(f.Invite) != "":
		rcfg.Mode = "tailcat"
		if f.PairKeyStdin && strings.TrimSpace(f.Invite) == "" {
			fmt.Print("Enter ESP32 pair_key (from wifi.txt): ")
			line, ok := readCLILine()
			if !ok {
				return nil, errors.New("未输入 pair_key")
			}
			rcfg.AuthMode = "pair_key"
			rcfg.PairKey = line
			rcfg.PairDerpHost = f.DerpHost
			rcfg.PairDerpPort = uint16(f.DerpPort)
			rcfg.PairStunPort = uint16(f.StunPort)
			rcfg.PairInsecure = !f.VerifyCert
		} else {
			inv := strings.TrimSpace(f.Invite)
			if inv == "" {
				fmt.Print("Paste ESP32 Tailcat invite (tc...): ")
				line, ok := readCLILine()
				if !ok {
					return nil, errors.New("未输入 Tailcat 邀请码")
				}
				inv = strings.TrimSpace(line)
			}
			rcfg.AuthMode = "invite"
			rcfg.Invite = inv
		}
	case f.Discover:
		rcfg.Mode = "discover"
	default:
		rcfg.Mode = "lan"
		rcfg.LANHost = f.LANHost
	}
	return dap.DialRemoteTransport(ctx, rcfg, logf)
}

// Prompts share one reader, so piped input is not swallowed by an earlier prompt's buffer.
var cliStdin = bufio.NewReader(os.Stdin)

func readCLILine() (string, bool) {
	line, err := cliStdin.ReadString('\n')
	if err != nil && line == "" {
		return "", false
	}
	return strings.TrimRight(line, "\r\n"), true
}

func confirmCLIDestructiveAction(action string) error {
	fmt.Fprintf(os.Stderr, "警告：即将执行高风险操作：%s\n确认继续请输入 yes 并回车（或重跑命令并附加 -yes 参数跳过确认）: ", action)
	line, ok := readCLILine()
	if !ok {
		return errors.New("未收到确认输入，已取消操作（非交互环境请显式附加 -yes 参数）")
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans != "y" && ans != "yes" {
		return errors.New("用户已取消操作")
	}
	return nil
}
