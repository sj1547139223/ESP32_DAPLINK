package main

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flasher"
)

// FlashChannelReq selects how the GUI reaches the CMSIS-DAP probe (USB, Remote, or Auto).
type FlashChannelReq struct {
	Channel      string       `json:"channel"`      // "auto" | "usb" | "remote"
	USBSelector  string       `json:"usbSelector"`  // "auto", serial, or devicePath
	SWDClockHz   uint32       `json:"swdClockHz"`   // default 2,000,000
	ProfileID    string       `json:"profileId"`    // for resolving saved DPAPI pair_key / invite
	RemoteConfig BridgeConfig `json:"remoteConfig"` // live form remote parameters
}

// FlashService coordinates firmware parsing, local/online .FLM algorithm management,
// target MCU probing, HEX/BIN flashing, and Read/Write Protection configuration.
type FlashService struct {
	store     *ProfileStore
	runner    *BridgeRunner
	algoStore *flashalgo.AlgoStore

	mu          sync.Mutex
	busy        bool
	cancellable bool
	cancelJob   context.CancelFunc
	loadedImage *flashalgo.FirmwareImage
	readImage   *flashalgo.FirmwareImage
}

func NewFlashService(store *ProfileStore, runner *BridgeRunner, algoDir string) (*FlashService, error) {
	// Always share flashalgo.DefaultAlgoDir() (%LOCALAPPDATA%\DAPLink-USB\algorithms) with CLI when algoDir is empty.
	as, err := flashalgo.NewAlgoStore(algoDir)
	if err != nil {
		return nil, err
	}
	return &FlashService{
		store:     store,
		runner:    runner,
		algoStore: as,
	}, nil
}

func summarizeFirmwareImage(img *flashalgo.FirmwareImage) map[string]any {
	if img == nil {
		return nil
	}
	return map[string]any{
		"fileName":       img.FileName,
		"format":         img.Format,
		"totalBytes":     img.TotalBytes,
		"lowestAddress":  img.LowestAddress,
		"highestAddress": img.HighestAddress,
		"segmentCount":   len(img.Segments),
		"crc32":          fmt.Sprintf("0x%08X", img.CRC32()),
	}
}

func (f *FlashService) BootstrapSnapshot() map[string]any {
	busy := f.isBusy()
	probes, _ := dap.ListUSBProbesEx(!busy)
	f.mu.Lock()
	loaded := f.loadedImage
	read := f.readImage
	f.mu.Unlock()
	profs, _ := flasher.LoadProtectionProfiles(flasher.ProtectionProfileDir(f.algoStore.Dir()))
	return map[string]any{
		"usbProbes":          probes,
		"chips":              flashalgo.CuratedChipCatalog(),
		"algos":              f.algoStore.List(),
		"catalog":            f.algoStore.SearchCatalog("", 50),
		"algoDir":            f.algoStore.Dir(),
		"protectionProfiles": profs,
		"busy":               busy,
		"hasLoaded":          loaded != nil,
		"hasRead":            read != nil,
		"loadedImage":        summarizeFirmwareImage(loaded),
		"readImage":          summarizeFirmwareImage(read),
	}
}

func (f *FlashService) isBusy() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.busy
}

func (f *FlashService) acquireJob(parent context.Context, timeout time.Duration) (context.Context, func(), error) {
	return f.acquireJobEx(parent, timeout, true)
}

func (f *FlashService) acquireJobEx(parent context.Context, timeout time.Duration, cancellable bool) (context.Context, func(), error) {
	f.mu.Lock()
	if f.busy {
		f.mu.Unlock()
		return nil, nil, errors.New("当前已有烧录或选项字节操作正在执行，请等待完成或点击取消")
	}
	var (
		ctx    context.Context
		cancel context.CancelFunc
	)
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(parent, timeout)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	f.busy = true
	f.cancellable = cancellable
	f.cancelJob = cancel
	f.mu.Unlock()

	release := func() {
		cancel()
		f.mu.Lock()
		f.busy = false
		f.cancellable = false
		f.cancelJob = nil
		f.mu.Unlock()
	}
	return ctx, release, nil
}

func (f *FlashService) CancelActiveJob() bool {
	f.mu.Lock()
	c := f.cancelJob
	canCancel := f.cancellable
	f.mu.Unlock()
	if c != nil && canCancel {
		c()
		return true
	}
	return false
}

func (f *FlashService) logf(level, format string, args ...any) {
	if f.runner != nil {
		f.runner.AppendSystemLog(level, fmt.Sprintf(format, args...))
	}
}

func (f *FlashService) emitFlashProgress(ev flasher.ProgressEvent) {
	if f.runner != nil {
		f.runner.BroadcastEvent(SSEEvent{
			Type:  "flash_progress",
			Flash: ev,
		})
	}
}

// openTransport connects to the probe over USB (physical wired or virtual wireless) or direct Remote (Tailcat / LAN),
// automatically avoiding session contention when the virtual USB bridge is already running!
func (f *FlashService) openTransport(ctx context.Context, req FlashChannelReq) (dap.Transport, error) {
	ch := strings.ToLower(strings.TrimSpace(req.Channel))
	if ch == "" {
		ch = "auto"
	}
	bridgeSt := BridgeStatus{}
	if f.runner != nil {
		bridgeSt = f.runner.Status()
	}

	switch ch {
	case "usb":
		sel := strings.TrimSpace(req.USBSelector)
		if sel == "" {
			sel = "auto"
		}
		return dap.OpenUSBProbe(ctx, sel)

	case "remote":
		// If the local virtual USB bridge is already connected and attached, route seamlessly
		// through its mounted virtual USB device (ESP32S3-NET-0001) instead of colliding on DAP-MUX!
		if bridgeSt.Running {
			if probes, err := dap.ListUSBProbesEx(true); err == nil {
				for _, p := range probes {
					if p.IsVirtualNet && p.ID != "" {
						f.logf("info", "[Flash] 检测到虚拟 USB 桥接正在运行，自动通过已挂载虚拟 USB (%s) 通信", p.Label)
						return dap.OpenUSBProbe(ctx, p.ID)
					}
				}
			}
		}
		return f.dialRemoteFromGUI(ctx, req.ProfileID, req.RemoteConfig)

	default: // "auto"
		sel := strings.TrimSpace(req.USBSelector)
		if sel != "" && !strings.EqualFold(sel, "auto") {
			// User explicitly chose a specific USB probe: NEVER silently fall back to a different probe!
			return dap.OpenUSBProbe(ctx, sel)
		}
		if probes, err := dap.ListUSBProbesEx(true); err == nil && len(probes) > 0 {
			// Prefer virtual USB when bridge is actively connected, otherwise first USB probe (e.g. physical USB).
			if bridgeSt.Running {
				for _, p := range probes {
					if p.IsVirtualNet && p.ID != "" {
						return dap.OpenUSBProbe(ctx, p.ID)
					}
				}
			}
			return dap.OpenUSBProbe(ctx, probes[0].ID)
		}
		// No local USB probe mounted -> dial remote directly over Tailcat / LAN!
		return f.dialRemoteFromGUI(ctx, req.ProfileID, req.RemoteConfig)
	}
}

func (f *FlashService) dialRemoteFromGUI(ctx context.Context, profileID string, cfg BridgeConfig) (dap.Transport, error) {
	if f.store != nil {
		p := f.store.profile(profileID)
		if strings.TrimSpace(cfg.Invite) == "" {
			cfg.Invite = p.Config.Invite
		}
		if normalizePairKey(cfg.PairKey) == "" {
			cfg.PairKey = p.Config.PairKey
		}
	}
	cfg.Normalize()

	rcfg := dap.RemoteConfig{
		Mode:           cfg.Mode,
		AuthMode:       cfg.AuthMode,
		Invite:         cfg.Invite,
		PairKey:        cfg.PairKey,
		PairDerpHost:   cfg.PairDerpHost,
		PairDerpPort:   uint16(cfg.PairDerpPort),
		PairStunPort:   uint16(cfg.PairStunPort),
		PairInsecure:   cfg.PairInsecure,
		AllowRelay:     cfg.AllowRelay,
		GatewayPortmap: cfg.GatewayPortmap,
		LANHost:        cfg.LANHost,
		Port:           uint16(cfg.Port),
		PacketSize:     1088,
		PacketCount:    16,
	}
	return dap.DialRemoteTransport(ctx, rcfg, func(format string, args ...any) {
		f.logf("info", format, args...)
	})
}

func decodeJSONLimit(r *http.Request, maxBytes int64, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBytes))
	return dec.Decode(dst)
}

func registerFlashRoutes(mux *http.ServeMux, requireAPI func(http.HandlerFunc) http.HandlerFunc, svc *FlashService) {
	// 1. List local USB probes (physical wired + virtual wireless)
	// Avoid active DAP_Info probing when a flash/protection job is running so bulk endpoints never collide.
	mux.HandleFunc("/api/flash/usb-probes", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		probes, err := dap.ListUSBProbesEx(!svc.isBusy())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "probes": probes})
	}))

	// 2. Parse & stage Intel HEX (.hex/.ihex) or binary (.bin) file
	mux.HandleFunc("/api/flash/parse-hex", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if svc.isBusy() {
			writeErr(w, http.StatusConflict, "当前正在执行烧录任务，请等待完成或取消后再更换固件文件")
			return
		}
		var req struct {
			FileName    string `json:"fileName"`
			DataBase64  string `json:"dataBase64"`
			BinBaseAddr string `json:"binBaseAddr"`
			Mode        string `json:"mode"`
		}
		if err := decodeJSONLimit(r, 32<<20, &req); err != nil {
			writeErr(w, http.StatusBadRequest, "读取固件数据失败: "+err.Error())
			return
		}
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataBase64))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "固件 Base64 解码失败: "+err.Error())
			return
		}
		binAddr := flashalgo.DefaultBinBaseAddr
		if s := strings.TrimSpace(req.BinBaseAddr); s != "" {
			v, perr := strconv.ParseUint(s, 0, 32)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "无效的 BIN 起始地址: "+s)
				return
			}
			binAddr = uint32(v)
		}
		img, err := flashalgo.ParseFirmwareBytes(req.FileName, raw, binAddr)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		mode := strings.ToLower(strings.TrimSpace(req.Mode))
		if mode != "ihex" {
			mode = "dump"
		}
		svc.mu.Lock()
		if svc.busy {
			svc.mu.Unlock()
			writeErr(w, http.StatusConflict, "当前正在执行烧录任务，请等待完成或取消后再更换固件文件")
			return
		}
		svc.loadedImage = img
		hasRead := svc.readImage != nil
		other := svc.readImage
		svc.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"image":        img,
			"crc32":        fmt.Sprintf("0x%08X", img.CRC32()),
			"segmentCount": len(img.Segments),
			"hexView":      buildHexViewResponse("loaded", img, other, true, hasRead, mode, 0, 0, 4096, -1),
		})
	}))

	// 2a. Rebase an already-staged raw .bin firmware image when the user edits BIN Base Address
	mux.HandleFunc("/api/flash/rebase-bin", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if svc.isBusy() {
			writeErr(w, http.StatusConflict, "当前正在执行烧录任务，请等待完成后再修改 BIN 基址")
			return
		}
		var req struct {
			BinBaseAddr string `json:"binBaseAddr"`
			Mode        string `json:"mode"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		s := strings.TrimSpace(req.BinBaseAddr)
		if s == "" {
			writeErr(w, http.StatusBadRequest, "请填写 BIN 烧录基址（如 0x08000000 或 0x00000000）")
			return
		}
		v, perr := strconv.ParseUint(s, 0, 32)
		if perr != nil {
			writeErr(w, http.StatusBadRequest, "无效的 BIN 起始地址: "+s)
			return
		}
		mode := strings.ToLower(strings.TrimSpace(req.Mode))
		if mode != "ihex" {
			mode = "dump"
		}

		svc.mu.Lock()
		if svc.busy {
			svc.mu.Unlock()
			writeErr(w, http.StatusConflict, "当前正在执行烧录任务，请等待完成后再修改 BIN 基址")
			return
		}
		if svc.loadedImage == nil {
			svc.mu.Unlock()
			writeErr(w, http.StatusBadRequest, "当前未加载固件文件")
			return
		}
		rebased, rerr := svc.loadedImage.RebaseBinary(uint32(v))
		if rerr != nil {
			svc.mu.Unlock()
			writeErr(w, http.StatusBadRequest, rerr.Error())
			return
		}
		svc.loadedImage = rebased
		other := svc.readImage
		hasRead := svc.readImage != nil
		svc.mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"image":        rebased,
			"crc32":        fmt.Sprintf("0x%08X", rebased.CRC32()),
			"segmentCount": len(rebased.Segments),
			"hexView":      buildHexViewResponse("loaded", rebased, other, true, hasRead, mode, 0, 0, 4096, -1),
		})
	}))

	// 2b. Select target MCU chip & auto-resolve algorithm:
	//     Local cached .FLM -> Built-in direct driver -> Auto-pull online .FLM to local cache!
	mux.HandleFunc("/api/flash/select-chip", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ChipID          string `json:"chipId"`
			CustomQuery     string `json:"customQuery"`
			AllowOnlinePull bool   `json:"allowOnlinePull"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		q := strings.TrimSpace(req.ChipID)
		if q == "" {
			q = strings.TrimSpace(req.CustomQuery)
		}
		if q == "" {
			writeErr(w, http.StatusBadRequest, "请选择或输入目标芯片型号")
			return
		}

		chip, ok := lookupOrCustomChip(q)
		if !ok {
			clean := strings.ToUpper(q)
			chip = flashalgo.ChipPreset{
				ID:               clean,
				Name:             clean,
				Vendor:           "Custom",
				Series:           clean,
				Core:             "Cortex-M",
				FlashBase:        0x08000000,
				FlashSizeKB:      128,
				RAMBase:          0x20000000,
				RAMSize:          16 * 1024,
				OBKind:           "none",
				HasBuiltinDirect: false,
				AlgoKeywords:     []string{clean},
			}
		}

		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()

		res, err := flashalgo.ResolveAlgorithmForChip(ctx, svc.algoStore, chip, req.AllowOnlinePull, func(msg string) {
			svc.logf("info", "[Chip] %s", msg)
		})
		if err != nil {
			svc.logf("warn", "[Chip] %v", err)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		level := "ok"
		if res.Strategy == "unavailable" {
			level = "warn"
		}
		svc.logf(level, "[Chip] %s -> %s", chip.Name, res.Message)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"resolution": res,
			"algos":      svc.algoStore.List(),
		})
	}))

	// 2c. Read Target MCU Flash over USB or Remote into the HEX Viewer window
	mux.HandleFunc("/api/flash/read-chip", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			FlashChannelReq
			ChipID      string `json:"chipId"`
			StartAddr   string `json:"startAddr"`
			LengthBytes uint32 `json:"lengthBytes"`
			Mode        string `json:"mode"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		var startAddr uint32
		if s := strings.TrimSpace(req.StartAddr); s != "" {
			v, perr := strconv.ParseUint(s, 0, 32)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "无效的起始地址: "+s)
				return
			}
			startAddr = uint32(v)
		}

		ctx, release, err := svc.acquireJob(r.Context(), 5*time.Minute)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		defer release()

		svc.emitFlashProgress(flasher.ProgressEvent{Stage: "connect", Percent: 2, Message: "正在打开调试探针准备读取芯片 Flash..."})
		tr, err := svc.openTransport(ctx, req.FlashChannelReq)
		if err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer tr.Close()

		swd := dap.NewClient(tr)
		clk := req.SWDClockHz
		if clk == 0 {
			clk = 2_000_000
		}
		if _, err := swd.ConnectSWD(ctx, clk); err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer swd.Disconnect(context.Background())

		chipOv := chipPresetToTargetOverride(req.ChipID)
		res, err := flasher.ReadTargetFlash(ctx, swd, flasher.ReadOptions{
			StartAddress: startAddr,
			StartSet:     strings.TrimSpace(req.StartAddr) != "",
			Length:       req.LengthBytes,
			ChipOverride: chipOv,
			Progress: func(ev flasher.ProgressEvent) {
				svc.emitFlashProgress(ev)
			},
		})
		if err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			svc.logf("err", "[Read] 读取芯片 Flash 失败: %v", err)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		svc.mu.Lock()
		svc.readImage = res.Image
		other := svc.loadedImage
		hasLoaded := svc.loadedImage != nil
		svc.mu.Unlock()

		svc.logf("ok", "[Read] 已读取 %s Flash: 0x%08X (%d 字节, CRC32=0x%08X, 耗时 %dms) -> 通道: %s",
			res.Chip.Name, res.Image.LowestAddress, res.Image.TotalBytes, res.CRC32, res.ElapsedMS, tr.ProbeInfo().Label)

		viewMode := strings.ToLower(strings.TrimSpace(req.Mode))
		if viewMode != "ihex" {
			viewMode = "dump"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"chip":      res.Chip,
			"probe":     tr.ProbeInfo(),
			"image":     res.Image,
			"crc32":     fmt.Sprintf("0x%08X", res.CRC32),
			"elapsedMs": res.ElapsedMS,
			"hexView":   buildHexViewResponse("read", res.Image, other, hasLoaded, true, viewMode, 0, 0, 4096, -1),
		})
	}))

	// 2d. Paginated HEX Display Window (supports Memory Hex+ASCII Dump and Intel HEX text, jump/find/skipFF/diff)
	mux.HandleFunc("/api/flash/hex-view", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		q := r.URL.Query()
		source := strings.ToLower(strings.TrimSpace(q.Get("source")))
		if source != "read" {
			source = "loaded"
		}
		mode := strings.ToLower(strings.TrimSpace(q.Get("mode")))
		if mode != "ihex" {
			mode = "dump"
		}
		segIdx, _ := strconv.Atoi(q.Get("seg"))
		offset, _ := strconv.Atoi(q.Get("offset"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 {
			limit = 4096
		}
		if limit > 16384 {
			limit = 16384
		}

		svc.mu.Lock()
		loaded := svc.loadedImage
		read := svc.readImage
		svc.mu.Unlock()

		var img, other *flashalgo.FirmwareImage
		if source == "read" {
			img, other = read, loaded
		} else {
			img, other = loaded, read
		}
		if img == nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"empty":     true,
				"source":    source,
				"mode":      mode,
				"hasLoaded": loaded != nil,
				"hasRead":   read != nil,
			})
			return
		}

		highlightOff := -1
		notice := ""

		if addrStr := strings.TrimSpace(q.Get("addr")); addrStr != "" {
			v, err := strconv.ParseUint(addrStr, 0, 32)
			if err != nil {
				writeErr(w, http.StatusBadRequest, "无效的地址格式: "+addrStr)
				return
			}
			sIdx, off, ok := img.FindSegmentForAddress(uint32(v))
			if !ok {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("地址 0x%08X 不在当前数据范围内", uint32(v)))
				return
			}
			segIdx = sIdx
			highlightOff = off
			offset = (off / limit) * limit
			notice = fmt.Sprintf("已跳转至地址 0x%08X", uint32(v))
		}

		if findStr := strings.TrimSpace(q.Get("find")); findStr != "" {
			clean := strings.NewReplacer(" ", "", "0x", "", "0X", "", ",", "", "-", "").Replace(findStr)
			needle, err := hex.DecodeString(clean)
			if err != nil || len(needle) == 0 {
				writeErr(w, http.StatusBadRequest, "搜索关键字须为有效十六进制字节（如 DE AD BE EF）")
				return
			}
			startSearch := offset
			if q.Get("after") == "1" {
				startSearch++
			}
			sIdx, off, found := img.FindBytes(needle, segIdx, startSearch)
			if !found {
				writeErr(w, http.StatusBadRequest, "未在当前数据中找到字节序列 "+strings.ToUpper(hex.EncodeToString(needle)))
				return
			}
			segIdx = sIdx
			highlightOff = off
			offset = (off / limit) * limit
			notice = fmt.Sprintf("已定位匹配字节 @ 0x%08X", img.Segments[segIdx].Address+uint32(off))
		}

		if q.Get("skipFF") == "1" {
			if segIdx < 0 || segIdx >= len(img.Segments) {
				segIdx = 0
			}
			if nonFF, ok := img.NextNonFFOffset(segIdx, offset); ok {
				offset = (nonFF / limit) * limit
				highlightOff = nonFF
				notice = fmt.Sprintf("已定位到首个非 0xFF 有效数据 @ 0x%08X", img.Segments[segIdx].Address+uint32(nonFF))
			} else {
				notice = "当前偏移之后全部为 0xFF 空白区"
			}
		}

		view := buildHexViewResponse(source, img, other, loaded != nil, read != nil, mode, segIdx, offset, limit, highlightOff)
		if notice != "" {
			view["notice"] = notice
		}
		view["ok"] = true
		writeJSON(w, http.StatusOK, view)
	}))

	// 2e. Export Loaded or Read image as standard .hex (Intel HEX) or .bin
	mux.HandleFunc("/api/flash/export", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))
		format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
		if format != "bin" {
			format = "hex"
		}

		svc.mu.Lock()
		var img *flashalgo.FirmwareImage
		if source == "read" {
			img = svc.readImage
		} else {
			img = svc.loadedImage
		}
		svc.mu.Unlock()

		if img == nil {
			writeErr(w, http.StatusBadRequest, "当前没有可导出的 HEX/BIN 数据")
			return
		}
		base := strings.TrimSuffix(img.FileName, filepath.Ext(img.FileName))
		if base == "" {
			base = "firmware"
		}
		ext := ".hex"
		contentType := "text/plain; charset=utf-8"
		if format == "bin" {
			ext = ".bin"
			contentType = "application/octet-stream"
		}
		fullName := base + ext
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Disposition", formatContentDisposition(fullName))
		w.Header().Set("Cache-Control", "no-store")
		if format == "bin" {
			_, _ = w.Write(img.RawBytes())
			return
		}
		_, _ = w.Write([]byte(flashalgo.EncodeIntelHex(img)))
	}))

	// 2f. Copy Read target Flash image into Loaded firmware buffer (for cloning / re-flashing)
	mux.HandleFunc("/api/flash/use-read-as-loaded", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			Mode string `json:"mode"`
		}
		_ = decodeJSON(r, &req)
		viewMode := strings.ToLower(strings.TrimSpace(req.Mode))
		if viewMode != "ihex" {
			viewMode = "dump"
		}
		svc.mu.Lock()
		if svc.busy {
			svc.mu.Unlock()
			writeErr(w, http.StatusConflict, "当前正在执行烧录任务，请等待完成或取消后再替换待烧录固件")
			return
		}
		if svc.readImage == nil {
			svc.mu.Unlock()
			writeErr(w, http.StatusBadRequest, "尚未读取芯片 Flash 数据")
			return
		}
		cpSegs := make([]flashalgo.Segment, len(svc.readImage.Segments))
		for i, s := range svc.readImage.Segments {
			cpSegs[i] = flashalgo.Segment{
				Address: s.Address,
				Data:    append([]byte(nil), s.Data...),
				Size:    len(s.Data),
			}
		}
		cloned := &flashalgo.FirmwareImage{
			Format:         svc.readImage.Format,
			FileName:       svc.readImage.FileName,
			Segments:       cpSegs,
			TotalBytes:     svc.readImage.TotalBytes,
			LowestAddress:  svc.readImage.LowestAddress,
			HighestAddress: svc.readImage.HighestAddress,
		}
		svc.loadedImage = cloned
		readImg := svc.readImage
		svc.mu.Unlock()

		svc.logf("ok", "[Flash] 已将芯片读出的 %s (%d 字节) 载入待烧录固件区", cloned.FileName, cloned.TotalBytes)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":           true,
			"image":        cloned,
			"crc32":        fmt.Sprintf("0x%08X", cloned.CRC32()),
			"segmentCount": len(cloned.Segments),
			"hexView":      buildHexViewResponse("loaded", cloned, readImg, true, true, viewMode, 0, 0, 4096, -1),
		})
	}))

	// 3. Probe target MCU & read live Read/Write Protection status + auto-match FLM algorithm
	mux.HandleFunc("/api/flash/probe-target", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req FlashChannelReq
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, release, err := svc.acquireJob(r.Context(), 35*time.Second)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		defer release()

		tr, err := svc.openTransport(ctx, req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer tr.Close()

		swd := dap.NewClient(tr)
		clk := req.SWDClockHz
		if clk == 0 {
			clk = 2_000_000
		}
		if _, err := swd.ConnectSWD(ctx, clk); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer swd.Disconnect(context.Background())
		defer swd.PreserveRunState(ctx)()

		chip, err := swd.IdentifyTarget(ctx)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		prot, perr := flasher.ReadProtectionWithProfiles(ctx, swd, chip, flasher.ProtectionProfileDir(svc.algoStore.Dir()))
		if perr != nil {
			prot = &flasher.ProtectionStatus{
				Supported: false,
				RDPText:   "读取失败: " + perr.Error(),
				WRPText:   "—",
			}
		}

		var needed uint32
		svc.mu.Lock()
		if svc.loadedImage != nil && svc.loadedImage.HighestAddress > svc.loadedImage.LowestAddress {
			needed = svc.loadedImage.HighestAddress - svc.loadedImage.LowestAddress
		}
		svc.mu.Unlock()
		recAlgo := svc.algoStore.MatchBest(chip.AlgoKeywords, chip.FlashBase, needed)
		matchedChip := flashalgo.MatchChipFromProbe(chip.Family, chip.Name, chip.FlashSizeKB)
		if matchedChip == nil && strings.HasPrefix(strings.ToUpper(chip.Name), "STM32") {
			fields := strings.FieldsFunc(chip.Name, func(r rune) bool {
				return r == ' ' || r == '/' || r == '(' || r == ')' || r == ','
			})
			if len(fields) > 0 {
				if custom, ok := flashalgo.CustomChipPreset(fields[0]); ok {
					if chip.FlashSizeKB > 0 {
						custom.FlashSizeKB = chip.FlashSizeKB
					}
					if chip.RAMSize > 0 {
						custom.RAMSize = chip.RAMSize
					}
					matchedChip = &custom
				}
			}
		}
		var resolution *flashalgo.AlgorithmResolution
		if matchedChip != nil {
			if rsl, rerr := flashalgo.ResolveAlgorithmForChip(ctx, svc.algoStore, *matchedChip, false, nil); rerr == nil {
				resolution = &rsl
			}
		}

		pInfo := tr.ProbeInfo()
		svc.logf("ok", "[Flash] 已识别芯片 %s (%s, DPIDR=0x%08X) | 通道: %s | 读保护: %s | 写保护: %s",
			chip.Name, chip.CoreName, chip.DPIDR, pInfo.Label, prot.RDPText, prot.WRPText)

		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"probe":           pInfo,
			"chip":            chip,
			"protection":      prot,
			"recommendedAlgo": recAlgo,
			"matchedChip":     matchedChip,
			"resolution":      resolution,
		})
	}))

	// 4. Standalone Read / Write Protection Apply
	mux.HandleFunc("/api/flash/protection/apply", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			FlashChannelReq
			ChipID      string `json:"chipId"`
			RDP         string `json:"rdp"` // "keep" | "level0" | "level1"
			WRP         string `json:"wrp"` // "keep" | "none" | "all" | "range" | "mask"
			StartSector uint32 `json:"startSector"`
			EndSector   uint32 `json:"endSector"`
			ProtectMask string `json:"protectMask"` // e.g. "0x0000000F"
			OptionAlgo  string `json:"optionAlgo"`  // optional *_OPT.FLM ID
			OptionHex   string `json:"optionHex"`   // optional raw hex bytes for *_OPT.FLM
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		patch, err := buildProtectionPatch(svc.algoStore, req.RDP, req.WRP, req.StartSector, req.EndSector, req.ProtectMask, req.OptionAlgo, req.OptionHex)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		// Option-Byte writes must NOT be cancelled mid-erase/write!
		ctx, release, err := svc.acquireJobEx(r.Context(), 60*time.Second, false)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		defer release()

		tr, err := svc.openTransport(ctx, req.FlashChannelReq)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer tr.Close()

		swd := dap.NewClient(tr)
		clk := req.SWDClockHz
		if clk == 0 {
			clk = 1_000_000
		}
		if _, err := swd.ConnectSWD(ctx, clk); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer swd.Disconnect(context.Background())

		chip, err := swd.IdentifyTarget(ctx)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if ov := chipPresetToTargetOverride(req.ChipID); ov != nil {
			flasher.MergeChipOverride(&chip, ov)
		}

		svc.logf("warn", "[Protect] 正在向 %s 写入选项字节 (RDP=%s, WRP=%s)...", chip.Name, patch.RDP, patch.WRP)
		st, err := flasher.ApplyProtectionWithProfiles(ctx, swd, chip, patch, patch.OptionFLM, svc.algoStore, flasher.ProtectionProfileDir(svc.algoStore.Dir()))
		if err != nil {
			svc.logf("err", "[Protect] 设置读/写保护失败: %v", err)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Protect] 保护设置已更新 -> 读保护: %s | 写保护: %s", st.RDPText, st.WRPText)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"chip":       chip,
			"protection": st,
		})
	}))

	// 5. Start HEX / BIN Firmware Flashing (with optional pre-unlock & post-protection)
	mux.HandleFunc("/api/flash/start", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			FlashChannelReq
			ChipID           string `json:"chipId"`
			FileName         string `json:"fileName"`
			DataBase64       string `json:"dataBase64"` // optional if already staged via /api/flash/parse-hex
			BinBaseAddr      string `json:"binBaseAddr"`
			AlgoID           string `json:"algoId"` // "" = auto-match or built-in
			RAMBase          string `json:"ramBase"`
			RAMSize          uint32 `json:"ramSize"`
			EraseMode        string `json:"eraseMode"` // "sector" | "chip"
			Verify           bool   `json:"verify"`
			ResetAfter       bool   `json:"resetAfter"`
			AutoUnlockBefore bool   `json:"autoUnlockBefore"`
			ApplyProtection  bool   `json:"applyProtection"`
			RDP              string `json:"rdp"`
			WRP              string `json:"wrp"`
			StartSector      uint32 `json:"startSector"`
			EndSector        uint32 `json:"endSector"`
			ProtectMask      string `json:"protectMask"`
		}
		if err := decodeJSONLimit(r, 32<<20, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}

		var (
			hasBinBase bool
			binAddr    = flashalgo.DefaultBinBaseAddr
		)
		if s := strings.TrimSpace(req.BinBaseAddr); s != "" {
			v, perr := strconv.ParseUint(s, 0, 32)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, "无效的 BIN 起始地址: "+s)
				return
			}
			binAddr = uint32(v)
			hasBinBase = true
		}

		var img *flashalgo.FirmwareImage
		if strings.TrimSpace(req.DataBase64) != "" {
			raw, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataBase64))
			if derr != nil {
				writeErr(w, http.StatusBadRequest, "解码固件内容失败: "+derr.Error())
				return
			}
			parsedImg, perr := flashalgo.ParseFirmwareBytes(req.FileName, raw, binAddr)
			if perr != nil {
				writeErr(w, http.StatusBadRequest, perr.Error())
				return
			}
			img = parsedImg
		} else {
			svc.mu.Lock()
			img = svc.loadedImage
			svc.mu.Unlock()
			if img != nil && img.Format == "bin" && hasBinBase && img.LowestAddress != binAddr {
				rebased, rerr := img.RebaseBinary(binAddr)
				if rerr != nil {
					writeErr(w, http.StatusBadRequest, rerr.Error())
					return
				}
				img = rebased
			}
		}
		if img == nil {
			writeErr(w, http.StatusBadRequest, "请先选择需要烧录的 .hex（或 .bin）固件文件")
			return
		}

		var postProt *flasher.ProtectionPatch
		if req.ApplyProtection {
			pp, perr := buildProtectionPatch(svc.algoStore, req.RDP, req.WRP, req.StartSector, req.EndSector, req.ProtectMask, "", "")
			if perr != nil {
				writeErr(w, http.StatusBadRequest, perr.Error())
				return
			}
			if pp.RDP != flasher.RDPModeKeep || pp.WRP != flasher.WRPModeKeep {
				postProt = &pp
			}
		}

		// Acquire a cancellable job without an upfront global deadline so online algorithm download
		// gets its own independent timeout and never eats into the actual SWD flashing time budget!
		jobCtx, release, err := svc.acquireJobEx(r.Context(), 0, true)
		if err != nil {
			writeErr(w, http.StatusConflict, err.Error())
			return
		}
		defer release()

		svc.mu.Lock()
		svc.loadedImage = img
		svc.mu.Unlock()

		var (
			parsedFLM   *flashalgo.ParsedFLM
			algoLabel   string
			ramBase     uint32
			ramSize     uint32 = req.RAMSize
			userRAMSize bool   = req.RAMSize > 0
		)
		if s := strings.TrimSpace(req.RAMBase); s != "" {
			if v, e := strconv.ParseUint(s, 0, 32); e == nil {
				ramBase = uint32(v)
			}
		}

		algoSel := strings.TrimSpace(req.AlgoID)
		chipOv := chipPresetToTargetOverride(req.ChipID)

		// Pre-resolve explicit FLM or explicit ChipID algorithm BEFORE opening SWD / starting the flash timer!
		if algoSel != "" && algoSel != "auto" && algoSel != "builtin" {
			ca, ok := svc.algoStore.Get(algoSel)
			if !ok {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("未在本地算法库中找到算法 %q", algoSel))
				return
			}
			pf, ferr := flashalgo.ParseFLMFile(ca.LocalPath)
			if ferr != nil {
				writeErr(w, http.StatusBadRequest, "解析 FLM 算法失败: "+ferr.Error())
				return
			}
			parsedFLM = pf
			algoLabel = ca.FileName
			if ramBase == 0 {
				ramBase = ca.RAMStart
			}
			if ramSize == 0 {
				ramSize = ca.RAMSize
			}
		} else if algoSel != "builtin" && strings.TrimSpace(req.ChipID) != "" {
			if preset, ok := lookupOrCustomChip(req.ChipID); ok {
				dlCtx, dlCancel := context.WithTimeout(jobCtx, 3*time.Minute)
				rsl, rerr := flashalgo.ResolveAlgorithmForChip(dlCtx, svc.algoStore, preset, true, func(msg string) {
					svc.emitFlashProgress(flasher.ProgressEvent{Stage: "load_algo", Percent: 5, Message: msg})
					svc.logf("info", "[Algo] %s", msg)
				})
				dlCancel()
				if rerr != nil {
					svc.logf("warn", "[Algo] %v", rerr)
				} else if rsl.Algo != nil {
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
		}

		// Start the dedicated SWD flashing timeout AFTER algorithm pre-resolution/download finishes.
		flashCtx, flashCancel := context.WithTimeout(jobCtx, 8*time.Minute)
		defer flashCancel()

		svc.emitFlashProgress(flasher.ProgressEvent{Stage: "connect", Percent: 2, Message: "正在打开调试探针通道..."})
		tr, err := svc.openTransport(flashCtx, req.FlashChannelReq)
		if err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer tr.Close()

		swd := dap.NewClient(tr)
		clk := req.SWDClockHz
		if clk == 0 {
			clk = 2_000_000
		}
		if _, err := swd.ConnectSWD(flashCtx, clk); err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		defer swd.Disconnect(context.Background())

		chip, _ := swd.IdentifyTarget(flashCtx)
		if !userRAMSize && chip.Family != "Cortex-M" && chip.RAMSize >= 2048 {
			// Prefer real probed silicon SRAM bounds over generic 16KB unannotated FLM defaults.
			ramSize = chip.RAMSize
		}

		if parsedFLM == nil && algoSel != "builtin" {
			if mp := flashalgo.MatchChipFromProbe(chip.Family, chip.Name, chip.FlashSizeKB); mp != nil {
				dlCtx, dlCancel := context.WithTimeout(jobCtx, 3*time.Minute)
				rsl, rerr := flashalgo.ResolveAlgorithmForChip(dlCtx, svc.algoStore, *mp, true, func(msg string) {
					svc.emitFlashProgress(flasher.ProgressEvent{Stage: "load_algo", Percent: 10, Message: msg})
					svc.logf("info", "[Algo] %s", msg)
				})
				dlCancel()
				if rerr != nil {
					svc.logf("warn", "[Algo] %v", rerr)
				} else if rsl.Algo != nil {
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
			} else {
				var needed uint32
				if img.HighestAddress > img.LowestAddress {
					needed = img.HighestAddress - img.LowestAddress
				}
				if best := svc.algoStore.MatchBest(chip.AlgoKeywords, chip.FlashBase, needed); best != nil {
					if pf, ferr := flashalgo.ParseFLMFile(best.LocalPath); ferr == nil {
						parsedFLM = pf
						algoLabel = best.FileName
						if ramBase == 0 {
							ramBase = best.RAMStart
						}
						if ramSize == 0 {
							ramSize = best.RAMSize
						}
					}
				}
			}
		}

		// Reset flash timer after any on-demand probe-driven download so full 8 minutes remain for erase+program+verify.
		execCtx, execCancel := context.WithTimeout(jobCtx, 8*time.Minute)
		defer execCancel()

		em := flasher.EraseSector
		if strings.EqualFold(req.EraseMode, "chip") {
			em = flasher.EraseChip
		}

		svc.logf("info", "[Flash] 开始烧录 %s (%d 字节, %d 段, 范围 0x%08X..0x%08X) -> 探针: %s",
			img.FileName, img.TotalBytes, len(img.Segments), img.LowestAddress, img.HighestAddress, tr.ProbeInfo().Label)

		res, err := flasher.ExecuteFlash(execCtx, swd, flasher.FlashOptions{
			Image:            img,
			FLM:              parsedFLM,
			AlgoName:         algoLabel,
			ChipOverride:     chipOv,
			RAMBase:          ramBase,
			RAMSize:          ramSize,
			EraseMode:        em,
			Verify:           req.Verify,
			ResetAfter:       req.ResetAfter,
			AutoUnlockBefore: req.AutoUnlockBefore,
			PostProtection:   postProt,
			Progress: func(ev flasher.ProgressEvent) {
				svc.emitFlashProgress(ev)
			},
		})
		if err != nil {
			svc.emitFlashProgress(flasher.ProgressEvent{Stage: "error", Percent: 0, Message: err.Error()})
			svc.logf("err", "[Flash] 烧录失败: %v", err)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Flash] 烧录成功！芯片=%s 算法=%s 大小=%dB 页数=%d 校验=%v 耗时=%dms",
			res.Chip.Name, res.AlgorithmUsed, res.BytesWritten, res.PagesWritten, res.Verified, res.ElapsedMS)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"result": res,
			"probe":  tr.ProbeInfo(),
		})
	}))

	// 6. Cancel active flash job
	mux.HandleFunc("/api/flash/cancel", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		cancelled := svc.CancelActiveJob()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cancelled": cancelled})
	}))

	// 7. Algorithm Repository Management (List / Search / Pull Online / Refresh Index / Scan Keil / Import / Delete / Sync to Probe MSC)
	mux.HandleFunc("/api/algos/list", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		q := r.URL.Query().Get("q")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"algos":   svc.algoStore.List(),
			"catalog": svc.algoStore.SearchCatalog(q, 60),
			"algoDir": svc.algoStore.Dir(),
		})
	}))

	mux.HandleFunc("/api/algos/refresh-index", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
		defer cancel()
		cnt, err := svc.algoStore.RefreshPidxIndex(ctx)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Algo] 已同步官方 Arm Keil CMSIS-Pack 索引，共收录 %d 个芯片包", cnt)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"count":   cnt,
			"catalog": svc.algoStore.SearchCatalog("", 60),
		})
	}))

	mux.HandleFunc("/api/algos/pull", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			PackIDOrURL string `json:"packIdOrUrl"`
			Filter      string `json:"filter"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()

		pulled, err := svc.algoStore.PullOnline(ctx, req.PackIDOrURL, req.Filter, func(msg string) {
			svc.logf("info", "[Algo] %s", msg)
		})
		if err != nil {
			svc.logf("err", "[Algo] 拉取烧录算法失败: %v", err)
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Algo] 成功拉取 %d 个 .FLM 烧录算法到本地 (%s)", len(pulled), svc.algoStore.Dir())
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":     true,
			"pulled": pulled,
			"algos":  svc.algoStore.List(),
		})
	}))

	mux.HandleFunc("/api/algos/scan-local", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		imported, err := svc.algoStore.ScanLocalKeilAndArmPacks()
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Algo] 已从本机 Keil / Arm Packs 扫描导入 %d 个 .FLM 算法", len(imported))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"imported": imported,
			"algos":    svc.algoStore.List(),
		})
	}))

	mux.HandleFunc("/api/algos/import", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var (
			fileName string
			vendor   string
			raw      []byte
		)
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		if strings.HasPrefix(ct, "multipart/form-data") {
			// Supports large .pack files up to 256 MB without base64 bloat!
			r.Body = http.MaxBytesReader(w, r.Body, 256<<20)
			if err := r.ParseMultipartForm(32 << 20); err != nil {
				writeErr(w, http.StatusBadRequest, "解析上传文件失败: "+err.Error())
				return
			}
			defer func() {
				if r.MultipartForm != nil {
					_ = r.MultipartForm.RemoveAll()
				}
			}()
			file, header, err := r.FormFile("file")
			if err != nil {
				writeErr(w, http.StatusBadRequest, "未找到上传的算法文件字段 file: "+err.Error())
				return
			}
			defer file.Close()
			raw, err = io.ReadAll(io.LimitReader(file, (256<<20)+1))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "读取上传算法文件失败: "+err.Error())
				return
			}
			if int64(len(raw)) > 256<<20 {
				writeErr(w, http.StatusBadRequest, "算法包大小超过 256 MB 上限")
				return
			}
			fileName = header.Filename
			vendor = strings.TrimSpace(r.FormValue("vendor"))
		} else {
			var req struct {
				FileName   string `json:"fileName"`
				DataBase64 string `json:"dataBase64"`
				Vendor     string `json:"vendor"`
			}
			if err := decodeJSONLimit(r, 120<<20, &req); err != nil {
				writeErr(w, http.StatusBadRequest, "读取上传算法文件失败: "+err.Error())
				return
			}
			var err error
			raw, err = base64.StdEncoding.DecodeString(strings.TrimSpace(req.DataBase64))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "Base64 解码失败: "+err.Error())
				return
			}
			fileName = req.FileName
			vendor = req.Vendor
		}
		imported, err := svc.algoStore.ImportBytes(fileName, raw, vendor)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		svc.logf("ok", "[Algo] 已导入 %s (%d 个 .FLM 算法)", fileName, len(imported))
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"imported": imported,
			"algos":    svc.algoStore.List(),
		})
	}))

	mux.HandleFunc("/api/algos/delete", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := svc.algoStore.Delete(req.ID); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"algos": svc.algoStore.List(),
		})
	}))

	mux.HandleFunc("/api/algos/sync-to-drive", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			ID    string `json:"id"`
			Drive string `json:"drive"`
		}
		if err := decodeJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		root, err := validateRemovableProbeDrive(req.Drive)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		ca, ok := svc.algoStore.Get(req.ID)
		if !ok {
			writeErr(w, http.StatusBadRequest, "未找到所选算法")
			return
		}
		raw, err := os.ReadFile(ca.LocalPath)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		algoDir := filepath.Join(root, "algo")
		if err := os.MkdirAll(algoDir, 0o755); err != nil {
			writeErr(w, http.StatusBadRequest, "创建探针 U 盘 algo 目录失败: "+err.Error())
			return
		}
		dst := filepath.Join(algoDir, ca.FileName)
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			writeErr(w, http.StatusBadRequest, "写入探针 U 盘失败: "+err.Error())
			return
		}
		svc.logf("ok", "[Algo] 已同步算法 %s 到探针 U 盘 %s（可供离线拖拽 HEX 烧录使用）", ca.FileName, dst)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": dst})
	}))

	// 8. Custom Declarative JSON Protection Profiles (<algoDir>/protections/*.json)
	mux.HandleFunc("/api/protections/profiles", requireAPI(func(w http.ResponseWriter, r *http.Request) {
		profDir := flasher.ProtectionProfileDir(svc.algoStore.Dir())
		switch r.Method {
		case http.MethodGet:
			list, err := flasher.LoadProtectionProfiles(profDir)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": profDir, "profiles": list})
		case http.MethodPost:
			defer r.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
			if err != nil {
				writeErr(w, http.StatusBadRequest, "读取保护配置失败: "+err.Error())
				return
			}
			saved, err := flasher.SaveProtectionProfile(profDir, raw)
			if err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			list, _ := flasher.LoadProtectionProfiles(profDir)
			svc.logf("ok", "[Protect] 已保存自定义保护配置 %s (%s)", saved.Name, saved.Mode)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profile": saved, "profiles": list})
		case http.MethodDelete:
			id := strings.TrimSpace(r.URL.Query().Get("id"))
			if err := flasher.DeleteProtectionProfile(profDir, id); err != nil {
				writeErr(w, http.StatusBadRequest, err.Error())
				return
			}
			list, _ := flasher.LoadProtectionProfiles(profDir)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "profiles": list})
		default:
			writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		}
	}))
}

func formatContentDisposition(fileName string) string {
	var ascii strings.Builder
	for _, r := range fileName {
		if r >= 0x20 && r <= 0x7E && r != '"' && r != '\\' && r != ';' {
			ascii.WriteRune(r)
		} else {
			ascii.WriteByte('_')
		}
	}
	fallback := strings.Trim(ascii.String(), "._ ")
	if fallback == "" {
		fallback = "firmware" + filepath.Ext(fileName)
	}
	encoded := url.PathEscape(fileName)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, encoded)
}

func buildProtectionPatch(
	store *flashalgo.AlgoStore,
	rdpStr, wrpStr string,
	startSec, endSec uint32,
	maskStr, optAlgoID, optHexStr string,
) (flasher.ProtectionPatch, error) {
	patch := flasher.ProtectionPatch{
		RDP:         flasher.RDPModeKeep,
		WRP:         flasher.WRPModeKeep,
		StartSector: startSec,
		EndSector:   endSec,
	}

	optAlgoID = strings.TrimSpace(optAlgoID)
	optHexStr = strings.TrimSpace(optHexStr)
	if optHexStr != "" && optAlgoID == "" {
		return patch, errors.New("已填写自定义选项字节十六进制数据，但尚未选择对应的 *_OPT.FLM 算法（如使用内置保护设置，请先清空自定义十六进制输入框）")
	}
	if optAlgoID != "" && optHexStr == "" {
		return patch, errors.New("已选择自定义选项字节算法，但尚未填写十六进制选项字节数据")
	}
	if optAlgoID != "" && optHexStr != "" {
		ca, ok := store.Get(optAlgoID)
		if !ok {
			return patch, fmt.Errorf("未找到选项字节算法 %q", optAlgoID)
		}
		pf, err := flashalgo.ParseFLMFile(ca.LocalPath)
		if err != nil {
			return patch, err
		}
		cleanHex := strings.NewReplacer(" ", "", "0x", "", "0X", "", ",", "", "\r", "", "\n", "").Replace(optHexStr)
		rawBytes, err := hex.DecodeString(cleanHex)
		if err != nil || len(rawBytes) == 0 {
			return patch, errors.New("自定义选项字节十六进制格式无效（示例: A5 5A FF 00）")
		}
		if err := flasher.CheckRawOptionBytesSafe(rawBytes, ca.FileName); err != nil {
			return patch, err
		}
		patch.OptionFLM = pf
		patch.OptionBytes = rawBytes
		patch.RAMBase = ca.RAMStart
		patch.RAMSize = ca.RAMSize
		return patch, nil
	}

	wrpSpec := strings.ToLower(strings.TrimSpace(wrpStr))
	switch wrpSpec {
	case "range":
		wrpSpec = fmt.Sprintf("range:%d-%d", startSec, endSec)
	case "mask":
		s := strings.TrimSpace(maskStr)
		if s == "" {
			return patch, errors.New("请填写写保护扇区掩码（例如 0x0000000F）")
		}
		wrpSpec = "mask:" + s
	}
	return flasher.ParseProtectionStrings(rdpStr, wrpSpec)
}

// lookupOrCustomChip resolves a listed preset, or an unlisted STM32 part number.
func lookupOrCustomChip(chipID string) (flashalgo.ChipPreset, bool) {
	if c, ok := flashalgo.LookupChip(chipID); ok {
		return c, true
	}
	return flashalgo.CustomChipPreset(chipID)
}

func chipPresetToTargetOverride(chipID string) *dap.TargetChipInfo {
	c, ok := lookupOrCustomChip(chipID)
	if !ok {
		return nil
	}
	return flasher.ChipPresetToTargetOverride(c)
}

type hexDumpRow struct {
	Address     uint32 `json:"address"`
	Offset      int    `json:"offset"`
	BytesHex    string `json:"bytesHex"`
	ASCII       string `json:"ascii"`
	AllFF       bool   `json:"allFF"`
	DiffMask    uint16 `json:"diffMask,omitempty"` // bit i == 1 when byte i differs from comparison buffer
	HighlightAt int    `json:"highlightAt"`        // -1 or 0..15
}

func buildHexViewResponse(
	source string,
	img, other *flashalgo.FirmwareImage,
	hasLoaded, hasRead bool,
	mode string,
	segIdx, offset, limit, highlightOff int,
) map[string]any {
	if img == nil || len(img.Segments) == 0 {
		return map[string]any{
			"empty":     true,
			"source":    source,
			"mode":      mode,
			"hasLoaded": hasLoaded,
			"hasRead":   hasRead,
		}
	}
	if segIdx < 0 || segIdx >= len(img.Segments) {
		segIdx = 0
	}
	seg := img.Segments[segIdx]
	if offset < 0 {
		offset = 0
	}
	if offset >= len(seg.Data) {
		offset = max(0, ((len(seg.Data)-1)/limit)*limit)
	}
	end := offset + limit
	if end > len(seg.Data) {
		end = len(seg.Data)
	}
	window := seg.Data[offset:end]
	winStartAddr := seg.Address + uint32(offset)

	type segMeta struct {
		Index   int    `json:"index"`
		Address uint32 `json:"address"`
		Size    int    `json:"size"`
	}
	segs := make([]segMeta, len(img.Segments))
	for i, s := range img.Segments {
		segs[i] = segMeta{Index: i, Address: s.Address, Size: len(s.Data)}
	}

	resp := map[string]any{
		"empty":          false,
		"source":         source,
		"mode":           mode,
		"hasLoaded":      hasLoaded,
		"hasRead":        hasRead,
		"fileName":       img.FileName,
		"format":         img.Format,
		"totalBytes":     img.TotalBytes,
		"lowestAddress":  img.LowestAddress,
		"highestAddress": img.HighestAddress,
		"crc32":          fmt.Sprintf("0x%08X", img.CRC32()),
		"segments":       segs,
		"segIndex":       segIdx,
		"segAddress":     seg.Address,
		"segSize":        len(seg.Data),
		"offset":         offset,
		"limit":          limit,
		"windowSize":     len(window),
		"page":           (offset / limit) + 1,
		"totalPages":     max(1, (len(seg.Data)+limit-1)/limit),
		"highlightOff":   highlightOff,
	}

	if mode == "ihex" {
		isLastPage := segIdx == len(img.Segments)-1 && end >= len(seg.Data)
		resp["ihexLines"] = flashalgo.EncodeIntelHexSlice(winStartAddr, window, isLastPage)
		return resp
	}

	// Build Memory Hex + ASCII Dump rows (16 bytes per row) + optional diff vs other buffer
	rows := make([]hexDumpRow, 0, (len(window)+15)/16)
	pageDiffBytes := 0
	for rOff := 0; rOff < len(window); rOff += 16 {
		rEnd := rOff + 16
		if rEnd > len(window) {
			rEnd = len(window)
		}
		chunk := window[rOff:rEnd]
		rowAddr := winStartAddr + uint32(rOff)
		absOff := offset + rOff

		allFF := true
		var ascii [16]byte
		var diffMask uint16
		for i, b := range chunk {
			if b != 0xFF {
				allFF = false
			}
			if b >= 0x20 && b <= 0x7E {
				ascii[i] = b
			} else {
				ascii[i] = '.'
			}
			if other != nil {
				if ob, exists := other.ByteAt(rowAddr + uint32(i)); exists && ob != b {
					diffMask |= 1 << uint(i)
					pageDiffBytes++
				}
			}
		}

		hl := -1
		if highlightOff >= absOff && highlightOff < absOff+len(chunk) {
			hl = highlightOff - absOff
		}

		rows = append(rows, hexDumpRow{
			Address:     rowAddr,
			Offset:      absOff,
			BytesHex:    strings.ToUpper(hex.EncodeToString(chunk)),
			ASCII:       string(ascii[:len(chunk)]),
			AllFF:       allFF,
			DiffMask:    diffMask,
			HighlightAt: hl,
		})
	}
	resp["rows"] = rows
	resp["pageDiffBytes"] = pageDiffBytes
	return resp
}
