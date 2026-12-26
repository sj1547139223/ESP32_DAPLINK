//go:build windows

package dap

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	// Official ARM CMSIS-DAP v2 WinUSB DeviceInterfaceGUID: {CDB3B5AD-293B-4663-AA36-1AAE46463776}
	guidCMSISDAPv2 = windows.GUID{
		Data1: 0xCDB3B5AD,
		Data2: 0x293B,
		Data3: 0x4663,
		Data4: [8]byte{0xAA, 0x36, 0x1A, 0xAE, 0x46, 0x46, 0x37, 0x76},
	}

	modSetupAPI = windows.NewLazySystemDLL("setupapi.dll")
	modWinUSB   = windows.NewLazySystemDLL("winusb.dll")
	modHID      = windows.NewLazySystemDLL("hid.dll")

	procSetupDiGetClassDevsW             = modSetupAPI.NewProc("SetupDiGetClassDevsW")
	procSetupDiDestroyDeviceInfoList     = modSetupAPI.NewProc("SetupDiDestroyDeviceInfoList")
	procSetupDiEnumDeviceInterfaces      = modSetupAPI.NewProc("SetupDiEnumDeviceInterfaces")
	procSetupDiGetDeviceInterfaceDetailW = modSetupAPI.NewProc("SetupDiGetDeviceInterfaceDetailW")

	procWinUsbInitialize             = modWinUSB.NewProc("WinUsb_Initialize")
	procWinUsbFree                   = modWinUSB.NewProc("WinUsb_Free")
	procWinUsbQueryInterfaceSettings = modWinUSB.NewProc("WinUsb_QueryInterfaceSettings")
	procWinUsbQueryPipe              = modWinUSB.NewProc("WinUsb_QueryPipe")
	procWinUsbSetPipePolicy          = modWinUSB.NewProc("WinUsb_SetPipePolicy")
	procWinUsbReadPipe               = modWinUSB.NewProc("WinUsb_ReadPipe")
	procWinUsbWritePipe              = modWinUSB.NewProc("WinUsb_WritePipe")
	procWinUsbFlushPipe              = modWinUSB.NewProc("WinUsb_FlushPipe")
	procWinUsbAbortPipe              = modWinUSB.NewProc("WinUsb_AbortPipe")

	procHidDGetHidGuid            = modHID.NewProc("HidD_GetHidGuid")
	procHidDGetAttributes         = modHID.NewProc("HidD_GetAttributes")
	procHidDGetProductString      = modHID.NewProc("HidD_GetProductString")
	procHidDGetManufacturerString = modHID.NewProc("HidD_GetManufacturerString")
	procHidDGetSerialNumberString = modHID.NewProc("HidD_GetSerialNumberString")

	vidPidPathRe = regexp.MustCompile(`(?i)vid_([0-9a-f]{4})&pid_([0-9a-f]{4})`)

	activeUSBMu        sync.Mutex
	activeUSBPaths     = make(map[string]struct{})
	lastKnownProbeInfo = make(map[string]ProbeInfo)
)

func normUSBPathKey(devPath string) string {
	return strings.ToLower(strings.TrimSpace(devPath))
}

func isUSBPathActive(devPath string) bool {
	activeUSBMu.Lock()
	_, ok := activeUSBPaths[normUSBPathKey(devPath)]
	activeUSBMu.Unlock()
	return ok
}

func acquireUSBPath(devPath string) bool {
	key := normUSBPathKey(devPath)
	activeUSBMu.Lock()
	defer activeUSBMu.Unlock()
	if _, busy := activeUSBPaths[key]; busy {
		return false
	}
	activeUSBPaths[key] = struct{}{}
	return true
}

func releaseUSBPath(devPath string) {
	activeUSBMu.Lock()
	delete(activeUSBPaths, normUSBPathKey(devPath))
	activeUSBMu.Unlock()
}

func getCachedProbeInfo(devPath string) (ProbeInfo, bool) {
	activeUSBMu.Lock()
	info, ok := lastKnownProbeInfo[normUSBPathKey(devPath)]
	activeUSBMu.Unlock()
	return info, ok
}

func setCachedProbeInfo(devPath string, info ProbeInfo) {
	activeUSBMu.Lock()
	lastKnownProbeInfo[normUSBPathKey(devPath)] = info
	activeUSBMu.Unlock()
}

// isCandidateCMSISDAPVID pre-filters HID device paths by VID so unrelated mice, keyboards,
// touchpads, and headsets are skipped before issuing CreateFile/HidD_* syscalls.
func isCandidateCMSISDAPVID(vid uint16) bool {
	switch vid {
	case 0x0D28, // ARM mbed / DAPLink
		0xC251, // Keil ULINK / CMSIS-DAP
		0x0483, // STMicroelectronics
		0x1FC9, // NXP
		0x1366, // SEGGER
		0x03EB, // Atmel / Microchip
		0x04D8, // Microchip
		0x1D50, // OpenMoko / CMSIS-DAP
		0x1209, // pid.codes open-source debuggers
		0x1A86, // WCH
		0x28E9, // GigaDevice
		0x2E8A, // Raspberry Pi Debug Probe
		0x303A, // Espressif ESP32-S2/S3
		0x10C4, // Silicon Labs
		0x0403, // FTDI
		0x0416, // Nuvoton
		0x2E3C, // Artery
		0x2544, // Artery legacy
		0x34B7, // Geehy
		0x04B4, // Cypress / Infineon
		0x1915, // Nordic Semiconductor
		0x16C0, // Van Ooijen / DIY CMSIS-DAP
		0xCAFE, // TinyUSB
		0x0451, // Texas Instruments
		0x2341, // Arduino
		0x239A, // Adafruit
		0x2886, // Seeed Studio
		0x15BA: // Olimex
		return true
	}
	return false
}

const (
	digcfPresent         = 0x00000002
	digcfDeviceInterface = 0x00000010

	pipeTransferTimeoutPolicy = 0x03
	usbdPipeTypeBulk          = 2
	usbdPipeTypeInterrupt     = 3
)

type spDeviceInterfaceData struct {
	cbSize             uint32
	interfaceClassGuid windows.GUID
	flags              uint32
	reserved           uintptr
}

type usbInterfaceDescriptor struct {
	bLength            uint8
	bDescriptorType    uint8
	bInterfaceNumber   uint8
	bAlternateSetting  uint8
	bNumEndpoints      uint8
	bInterfaceClass    uint8
	bInterfaceSubClass uint8
	bInterfaceProtocol uint8
	iInterface         uint8
}

type winusbPipeInformation struct {
	pipeType          uint32
	pipeId            uint8
	maximumPacketSize uint16
	interval          uint8
}

type hiddAttributes struct {
	size          uint32
	vendorID      uint16
	productID     uint16
	versionNumber uint16
}

func enumDeviceInterfacePaths(guid *windows.GUID) ([]string, error) {
	r0, _, e1 := procSetupDiGetClassDevsW.Call(
		uintptr(unsafe.Pointer(guid)),
		0,
		0,
		digcfPresent|digcfDeviceInterface,
	)
	if r0 == 0 || windows.Handle(r0) == windows.InvalidHandle {
		if e1 != nil && e1 != syscall.Errno(0) {
			return nil, e1
		}
		return nil, nil
	}
	devInfo := windows.Handle(r0)
	defer procSetupDiDestroyDeviceInfoList.Call(uintptr(devInfo))

	var paths []string
	detailHeaderSize := uint32(6)
	if unsafe.Sizeof(uintptr(0)) == 8 {
		detailHeaderSize = 8
	}

	for idx := uint32(0); ; idx++ {
		var ifData spDeviceInterfaceData
		ifData.cbSize = uint32(unsafe.Sizeof(ifData))
		ok, _, _ := procSetupDiEnumDeviceInterfaces.Call(
			uintptr(devInfo),
			0,
			uintptr(unsafe.Pointer(guid)),
			uintptr(idx),
			uintptr(unsafe.Pointer(&ifData)),
		)
		if ok == 0 {
			break
		}

		var reqSize uint32
		procSetupDiGetDeviceInterfaceDetailW.Call(
			uintptr(devInfo),
			uintptr(unsafe.Pointer(&ifData)),
			0,
			0,
			uintptr(unsafe.Pointer(&reqSize)),
			0,
		)
		if reqSize < detailHeaderSize {
			continue
		}

		buf := make([]byte, reqSize)
		*(*uint32)(unsafe.Pointer(&buf[0])) = detailHeaderSize
		ok, _, _ = procSetupDiGetDeviceInterfaceDetailW.Call(
			uintptr(devInfo),
			uintptr(unsafe.Pointer(&ifData)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(reqSize),
			0,
			0,
		)
		if ok == 0 {
			continue
		}

		// Path starts immediately at offset 4 (after DWORD cbSize) in UTF-16LE.
		u16Slice := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[4])), (reqSize-4)/2)
		path := windows.UTF16ToString(u16Slice)
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

func parsePathVIDPIDSerial(devPath string) (vid, pid uint16, serial string) {
	if m := vidPidPathRe.FindStringSubmatch(devPath); len(m) == 3 {
		if v, err := strconv.ParseUint(m[1], 16, 16); err == nil {
			vid = uint16(v)
		}
		if p, err := strconv.ParseUint(m[2], 16, 16); err == nil {
			pid = uint16(p)
		}
	}
	// Device path format: \\?\usb#vid_0d28&pid_0204#esp32s3-0001#{guid}
	// or composite MI_00: \\?\usb#vid_0d28&pid_0204&mi_00#7&12345&0&0000#{guid}
	parts := strings.Split(devPath, "#")
	if len(parts) >= 3 {
		cand := parts[2]
		if !strings.Contains(cand, "&") {
			serial = strings.ToUpper(cand)
		}
	}
	return vid, pid, serial
}

// ListUSBProbes enumerates all connected local USB CMSIS-DAP probes, including both
// physical wired USB probes (ESP32S3-0001) and wireless virtual USB probes (ESP32S3-NET-0001).
func ListUSBProbes() ([]ProbeInfo, error) {
	return ListUSBProbesEx(true)
}

// ListUSBProbesEx enumerates local USB CMSIS-DAP probes. When probeDAPInfo is false
// (or when a specific WinUSB device path is currently held open by an active task),
// it avoids sending DAP_Info packets to that handle so running flash sessions are never disturbed.
func ListUSBProbesEx(probeDAPInfo bool) ([]ProbeInfo, error) {
	var probes []ProbeInfo

	// 1. CMSIS-DAP v2 WinUSB devices
	winusbPaths, _ := enumDeviceInterfacePaths(&guidCMSISDAPv2)
	for _, p := range winusbPaths {
		vid, pid, pathSerial := parsePathVIDPIDSerial(p)
		info := ProbeInfo{
			ID:          "usb:" + strings.ToLower(p),
			Source:      "usb",
			Kind:        "winusb",
			DevicePath:  p,
			VID:         vid,
			PID:         pid,
			Serial:      pathSerial,
			Product:     "CMSIS-DAP v2",
			PacketSize:  64,
			PacketCount: 1,
		}
		if cached, ok := getCachedProbeInfo(p); ok {
			if cached.Vendor != "" {
				info.Vendor = cached.Vendor
			}
			if cached.Product != "" {
				info.Product = cached.Product
			}
			if cached.Serial != "" {
				info.Serial = cached.Serial
			}
			if cached.PacketSize >= 64 {
				info.PacketSize = cached.PacketSize
			}
			if cached.PacketCount >= 1 {
				info.PacketCount = cached.PacketCount
			}
		}
		// Lightly inspect DAP_Info ONLY when allowed AND the handle is not open in-process or exclusively held elsewhere.
		if probeDAPInfo && !isUSBPathActive(p) {
			if tr, err := openWinUSBPath(p, 400*time.Millisecond); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				if v, e := QueryDAPInfoString(ctx, tr, InfoIDVendor); e == nil && v != "" {
					info.Vendor = v
				}
				if prod, e := QueryDAPInfoString(ctx, tr, InfoIDProduct); e == nil && prod != "" {
					info.Product = prod
				}
				if ser, e := QueryDAPInfoString(ctx, tr, InfoIDSerial); e == nil && ser != "" {
					info.Serial = ser
				}
				if sz, cnt, e := QueryDAPPacketLimits(ctx, tr); e == nil {
					info.PacketSize = sz
					info.PacketCount = cnt
				}
				cancel()
				_ = tr.Close()
				setCachedProbeInfo(p, info)
			}
		}
		info.IsVirtualNet = strings.Contains(strings.ToUpper(info.Serial), "-NET-") ||
			strings.Contains(strings.ToUpper(info.Product), "(NET)")
		tag := "有线物理 USB"
		if info.IsVirtualNet {
			tag = "无线虚拟 USB"
		}
		serDisp := info.Serial
		if serDisp == "" {
			serDisp = fmt.Sprintf("%04X:%04X", info.VID, info.PID)
		}
		info.Label = fmt.Sprintf("[%s · WinUSB v2] %s (%s)", tag, info.Product, serDisp)
		probes = append(probes, info)
	}

	// 2. CMSIS-DAP v1 HID devices
	var hidGUID windows.GUID
	procHidDGetHidGuid.Call(uintptr(unsafe.Pointer(&hidGUID)))
	hidPaths, _ := enumDeviceInterfacePaths(&hidGUID)
	for _, p := range hidPaths {
		vid, _, _ := parsePathVIDPIDSerial(p)
		if !isCandidateCMSISDAPVID(vid) {
			continue
		}
		if isUSBPathActive(p) {
			if cached, ok := getCachedProbeInfo(p); ok {
				probes = append(probes, cached)
				continue
			}
		}
		u16Path, err := windows.UTF16PtrFromString(p)
		if err != nil {
			continue
		}
		// Open with 0 access first so reading HID strings never disturbs keyboards/mice/active sessions.
		h, err := windows.CreateFile(
			u16Path,
			0,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
			nil,
			windows.OPEN_EXISTING,
			0,
			0,
		)
		if err != nil || h == windows.InvalidHandle {
			continue
		}
		var attr hiddAttributes
		attr.size = uint32(unsafe.Sizeof(attr))
		okAttr, _, _ := procHidDGetAttributes.Call(uintptr(h), uintptr(unsafe.Pointer(&attr)))
		prod := readHidString(procHidDGetProductString, h)
		mfg := readHidString(procHidDGetManufacturerString, h)
		ser := readHidString(procHidDGetSerialNumberString, h)
		_ = windows.CloseHandle(h)

		if okAttr == 0 {
			continue
		}
		upperProd := strings.ToUpper(prod)
		if !strings.Contains(upperProd, "CMSIS-DAP") && !strings.Contains(upperProd, "DAPLINK") && attr.vendorID != 0x0D28 {
			continue
		}
		if prod == "" {
			prod = "CMSIS-DAP v1 (HID)"
		}
		isNet := strings.Contains(strings.ToUpper(ser), "-NET-") || strings.Contains(upperProd, "(NET)")
		tag := "有线物理 USB"
		if isNet {
			tag = "无线虚拟 USB"
		}
		serDisp := ser
		if serDisp == "" {
			serDisp = fmt.Sprintf("%04X:%04X", attr.vendorID, attr.productID)
		}
		info := ProbeInfo{
			ID:           "usb:" + strings.ToLower(p),
			Source:       "usb",
			Kind:         "hid",
			DevicePath:   p,
			Vendor:       mfg,
			Product:      prod,
			Serial:       ser,
			VID:          attr.vendorID,
			PID:          attr.productID,
			IsVirtualNet: isNet,
			PacketSize:   64,
			PacketCount:  1,
			Label:        fmt.Sprintf("[%s · HID v1] %s (%s)", tag, prod, serDisp),
		}
		setCachedProbeInfo(p, info)
		probes = append(probes, info)
	}

	// Sort: prioritize physical ESP32S3 / virtual ESP32S3-NET WinUSB v2 probes ahead of generic HID v1.
	sort.SliceStable(probes, func(i, j int) bool {
		if probes[i].Kind != probes[j].Kind {
			return probes[i].Kind == "winusb"
		}
		return probes[i].Serial < probes[j].Serial
	})
	return probes, nil
}

func readHidString(proc *windows.LazyProc, h windows.Handle) string {
	buf := make([]uint16, 128)
	ok, _, _ := proc.Call(uintptr(h), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2))
	if ok == 0 {
		return ""
	}
	return strings.TrimSpace(windows.UTF16ToString(buf))
}

// OpenUSBProbe opens a USB CMSIS-DAP probe matched by ID, Serial number, DevicePath, or empty (auto-pick first).
func OpenUSBProbe(ctx context.Context, selector string) (Transport, error) {
	sel := strings.TrimSpace(selector)
	// Try fast passive enumeration first when caller gave an explicit ID/DevicePath so we don't probe unrelated busy devices.
	probes, err := ListUSBProbesEx(false)
	if err != nil {
		return nil, err
	}
	matchProbe := func(list []ProbeInfo) *ProbeInfo {
		if len(list) == 0 {
			return nil
		}
		if sel == "" || strings.EqualFold(sel, "auto") {
			return &list[0]
		}
		for i := range list {
			p := &list[i]
			if (p.ID != "" && strings.EqualFold(p.ID, sel)) ||
				(p.Serial != "" && strings.EqualFold(p.Serial, sel)) ||
				(p.DevicePath != "" && strings.EqualFold(p.DevicePath, sel)) ||
				(strings.EqualFold(sel, "net") && p.IsVirtualNet) ||
				(strings.EqualFold(sel, "physical") && !p.IsVirtualNet) {
				return p
			}
		}
		return nil
	}

	chosen := matchProbe(probes)
	if chosen == nil && len(probes) > 0 && sel != "" && !strings.EqualFold(sel, "auto") {
		// Serial or virtual-net tag might only be known via DAP_Info (e.g. composite MI_00 paths); do a safe active query.
		if activeList, aerr := ListUSBProbesEx(true); aerr == nil {
			probes = activeList
			chosen = matchProbe(probes)
		}
	}
	if len(probes) == 0 {
		return nil, errors.New("未检测到任何本地 USB CMSIS-DAP 探针（请插入有线 USB 探针，或先启动虚拟 USB 桥接）")
	}
	if chosen == nil {
		return nil, fmt.Errorf("未找到匹配的 USB 探针 %q（当前在线 %d 个探针）", selector, len(probes))
	}

	if chosen.Kind == "hid" {
		return openHIDProbe(ctx, *chosen)
	}
	return openWinUSBProbe(ctx, *chosen)
}

type winUSBTransport struct {
	mu           sync.Mutex
	fileHandle   windows.Handle
	usbHandle    uintptr
	pipeOut      uint8
	pipeIn       uint8
	inMPS        int
	info         ProbeInfo
	acquiredPath string
	closed       bool
}

func openWinUSBPath(devPath string, timeout time.Duration) (*winUSBTransport, error) {
	if !acquireUSBPath(devPath) {
		return nil, errors.New("该 USB 探针正被当前程序中的另一项任务占用，请等待完成后重试")
	}
	u16, err := windows.UTF16PtrFromString(devPath)
	if err != nil {
		releaseUSBPath(devPath)
		return nil, err
	}
	// Open exclusively (dwShareMode = 0) so a second tab, probe refresh, or another process
	// cannot interleave CMSIS-DAP Bulk IN/OUT packets mid-flash.
	fh, err := windows.CreateFile(
		u16,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil || fh == windows.InvalidHandle {
		releaseUSBPath(devPath)
		return nil, fmt.Errorf("打开 WinUSB 设备失败（可能正被 Keil/OpenOCD 或其他窗口占用）: %w", err)
	}

	var winusbH uintptr
	ok, _, e1 := procWinUsbInitialize.Call(uintptr(fh), uintptr(unsafe.Pointer(&winusbH)))
	if ok == 0 || winusbH == 0 {
		_ = windows.CloseHandle(fh)
		releaseUSBPath(devPath)
		return nil, fmt.Errorf("WinUsb_Initialize 失败: %v", e1)
	}

	var ifDesc usbInterfaceDescriptor
	ok, _, e1 = procWinUsbQueryInterfaceSettings.Call(winusbH, 0, uintptr(unsafe.Pointer(&ifDesc)))
	if ok == 0 {
		procWinUsbFree.Call(winusbH)
		_ = windows.CloseHandle(fh)
		releaseUSBPath(devPath)
		return nil, fmt.Errorf("WinUsb_QueryInterfaceSettings 失败: %v", e1)
	}

	var pipeOut, pipeIn uint8
	inMPS := 64
	for i := uint8(0); i < ifDesc.bNumEndpoints; i++ {
		var pi winusbPipeInformation
		ok, _, _ := procWinUsbQueryPipe.Call(winusbH, 0, uintptr(i), uintptr(unsafe.Pointer(&pi)))
		if ok == 0 {
			continue
		}
		if pi.pipeType != usbdPipeTypeBulk && pi.pipeType != usbdPipeTypeInterrupt {
			continue
		}
		if (pi.pipeId & 0x80) == 0 {
			if pipeOut == 0 {
				pipeOut = pi.pipeId
			}
		} else {
			if pipeIn == 0 {
				pipeIn = pi.pipeId
				if pi.maximumPacketSize > 0 {
					inMPS = int(pi.maximumPacketSize)
				}
			}
		}
	}
	if pipeOut == 0 || pipeIn == 0 {
		procWinUsbFree.Call(winusbH)
		_ = windows.CloseHandle(fh)
		releaseUSBPath(devPath)
		return nil, errors.New("WinUSB 接口未找到 CMSIS-DAP Bulk IN/OUT 端点")
	}

	ms := uint32(timeout.Milliseconds())
	if ms < 200 {
		ms = 200
	}
	procWinUsbSetPipePolicy.Call(winusbH, uintptr(pipeOut), pipeTransferTimeoutPolicy, 4, uintptr(unsafe.Pointer(&ms)))
	procWinUsbSetPipePolicy.Call(winusbH, uintptr(pipeIn), pipeTransferTimeoutPolicy, 4, uintptr(unsafe.Pointer(&ms)))
	procWinUsbFlushPipe.Call(winusbH, uintptr(pipeIn))

	return &winUSBTransport{
		fileHandle:   fh,
		usbHandle:    winusbH,
		pipeOut:      pipeOut,
		pipeIn:       pipeIn,
		inMPS:        inMPS,
		acquiredPath: devPath,
		info: ProbeInfo{
			Source:      "usb",
			Kind:        "winusb",
			DevicePath:  devPath,
			PacketSize:  inMPS,
			PacketCount: 1,
		},
	}, nil
}

func openWinUSBProbe(ctx context.Context, baseInfo ProbeInfo) (Transport, error) {
	tr, err := openWinUSBPath(baseInfo.DevicePath, 8*time.Second)
	if err != nil {
		return nil, err
	}
	tr.info = baseInfo
	if tr.info.PacketSize < 64 {
		tr.info.PacketSize = tr.inMPS
	}
	// Query actual negotiated packet size & strings over CMSIS-DAP.
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if sz, cnt, qerr := QueryDAPPacketLimits(qctx, tr); qerr == nil {
		tr.info.PacketSize = sz
		tr.info.PacketCount = cnt
	}
	if prod, qerr := QueryDAPInfoString(qctx, tr, InfoIDProduct); qerr == nil && prod != "" {
		tr.info.Product = prod
	}
	if ser, qerr := QueryDAPInfoString(qctx, tr, InfoIDSerial); qerr == nil && ser != "" {
		tr.info.Serial = ser
	}
	tr.info.IsVirtualNet = strings.Contains(strings.ToUpper(tr.info.Serial), "-NET-") ||
		strings.Contains(strings.ToUpper(tr.info.Product), "(NET)")
	return tr, nil
}

func (t *winUSBTransport) PacketSize() int      { return t.info.PacketSize }
func (t *winUSBTransport) PacketCount() int     { return t.info.PacketCount }
func (t *winUSBTransport) ProbeInfo() ProbeInfo { return t.info }

func (t *winUSBTransport) readCapBytes() int {
	readCap := t.info.PacketSize
	if readCap < t.inMPS {
		readCap = t.inMPS
	}
	if readCap < 64 {
		readCap = 64
	}
	return readCap
}

func (t *winUSBTransport) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(cmd) == 0 {
		return nil, errors.New("empty CMSIS-DAP command")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("WinUSB transport closed")
	}
	return t.execDAPLocked(cmd)
}

func (t *winUSBTransport) writeDAPLocked(cmd []byte) error {
	var written uint32
	ok, _, e1 := procWinUsbWritePipe.Call(
		t.usbHandle,
		uintptr(t.pipeOut),
		uintptr(unsafe.Pointer(&cmd[0])),
		uintptr(len(cmd)),
		uintptr(unsafe.Pointer(&written)),
		0,
	)
	if ok == 0 {
		return fmt.Errorf("WinUSB write pipe failed: %v", e1)
	}
	return nil
}

func (t *winUSBTransport) readDAPLocked() ([]byte, error) {
	buf := make([]byte, t.readCapBytes())
	var got uint32
	ok, _, e1 := procWinUsbReadPipe.Call(
		t.usbHandle,
		uintptr(t.pipeIn),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&got)),
		0,
	)
	if ok == 0 {
		return nil, fmt.Errorf("WinUSB read pipe failed: %v", e1)
	}
	return buf[:got], nil
}

func (t *winUSBTransport) execDAPLocked(cmd []byte) ([]byte, error) {
	if err := t.writeDAPLocked(cmd); err != nil {
		return nil, err
	}
	if cmd[0] == CmdTransferAbort {
		return nil, nil
	}
	return t.readDAPLocked()
}

// ExecDAPBatch pipelines up to PacketCount independent CMSIS-DAP commands per window by
// bursting Bulk OUT writes in strict sequential FIFO order (each completed immediately in
// local USB/IP RAM and pipelined onto Tailcat/LAN by dap-usb) and then reading back the
// Bulk IN responses one-by-one. Keeping at most 1 active URB per pipe inside WinUSB/usbip-win2
// prevents kernel multi-IRP reordering and preserves multi-512B response reassembly (e.g. 1088B mode).
func (t *winUSBTransport) ExecDAPBatch(ctx context.Context, cmds [][]byte) ([][]byte, error) {
	if len(cmds) == 0 {
		return nil, nil
	}
	for _, cmd := range cmds {
		if len(cmd) == 0 || cmd[0] == CmdTransferAbort {
			out := make([][]byte, 0, len(cmds))
			for _, c := range cmds {
				r, err := t.ExecDAP(ctx, c)
				if err != nil {
					return nil, err
				}
				out = append(out, r)
			}
			return out, nil
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("WinUSB transport closed")
	}

	limit := t.info.PacketCount
	if limit <= 1 || len(cmds) <= 1 {
		out := make([][]byte, 0, len(cmds))
		for _, c := range cmds {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			r, err := t.execDAPLocked(c)
			if err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, nil
	}
	if limit > 16 {
		limit = 16
	}

	out := make([][]byte, 0, len(cmds))
	for off := 0; off < len(cmds); off += limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := off + limit
		if end > len(cmds) {
			end = len(cmds)
		}
		batch := cmds[off:end]
		if len(batch) == 1 {
			r, err := t.execDAPLocked(batch[0])
			if err != nil {
				return nil, err
			}
			out = append(out, r)
			continue
		}

		n := len(batch)
		batchResps := make([][]byte, n)
		var (
			readErr error
			wg      sync.WaitGroup
		)
		// Run exactly 1 sequential Bulk IN reader concurrently with 1 sequential Bulk OUT writer:
		// - At most 1 OUT URB and 1 IN URB exist in WinUSB/usbip-win2 at any instant, guaranteeing
		//   strict FIFO ordering without kernel multi-IRP reordering across variable-size 1K chunks.
		// - Concurrent draining prevents Bulk pipe buffer deadlocks even if PacketCount exceeds the
		//   active USB/IP or physical probe window.
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				r, rerr := t.readDAPLocked()
				if rerr != nil {
					readErr = rerr
					procWinUsbAbortPipe.Call(t.usbHandle, uintptr(t.pipeOut))
					return
				}
				batchResps[i] = r
			}
		}()

		var writeErr error
		for _, c := range batch {
			if err := t.writeDAPLocked(c); err != nil {
				writeErr = err
				procWinUsbAbortPipe.Call(t.usbHandle, uintptr(t.pipeIn))
				break
			}
		}
		wg.Wait()

		if writeErr != nil || readErr != nil {
			procWinUsbAbortPipe.Call(t.usbHandle, uintptr(t.pipeOut))
			procWinUsbAbortPipe.Call(t.usbHandle, uintptr(t.pipeIn))
			procWinUsbFlushPipe.Call(t.usbHandle, uintptr(t.pipeIn))
			if writeErr != nil {
				return nil, writeErr
			}
			return nil, readErr
		}
		out = append(out, batchResps...)
	}
	return out, nil
}

func (t *winUSBTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	if t.usbHandle != 0 {
		procWinUsbFree.Call(t.usbHandle)
		t.usbHandle = 0
	}
	if t.fileHandle != 0 && t.fileHandle != windows.InvalidHandle {
		_ = windows.CloseHandle(t.fileHandle)
		t.fileHandle = windows.InvalidHandle
	}
	if t.acquiredPath != "" {
		releaseUSBPath(t.acquiredPath)
		t.acquiredPath = ""
	}
	return nil
}

type hidTransport struct {
	mu           sync.Mutex
	handle       windows.Handle
	info         ProbeInfo
	acquiredPath string
	closed       bool
}

func openHIDProbe(ctx context.Context, baseInfo ProbeInfo) (Transport, error) {
	if !acquireUSBPath(baseInfo.DevicePath) {
		return nil, errors.New("该 HID 探针正被当前程序中的另一项任务占用，请等待完成后重试")
	}
	u16, err := windows.UTF16PtrFromString(baseInfo.DevicePath)
	if err != nil {
		releaseUSBPath(baseInfo.DevicePath)
		return nil, err
	}
	// Open exclusively (dwShareMode = 0) so another tab/process cannot interleave HID reports.
	h, err := windows.CreateFile(
		u16,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil || h == windows.InvalidHandle {
		releaseUSBPath(baseInfo.DevicePath)
		return nil, fmt.Errorf("打开 CMSIS-DAP HID 设备失败（可能正被其他程序占用）: %w", err)
	}
	baseInfo.PacketSize = 64
	baseInfo.PacketCount = 1
	tr := &hidTransport{handle: h, info: baseInfo, acquiredPath: baseInfo.DevicePath}
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if ser, qerr := QueryDAPInfoString(qctx, tr, InfoIDSerial); qerr == nil && ser != "" {
		tr.info.Serial = ser
	}
	return tr, nil
}

func (t *hidTransport) PacketSize() int      { return 64 }
func (t *hidTransport) PacketCount() int     { return 1 }
func (t *hidTransport) ProbeInfo() ProbeInfo { return t.info }

func (t *hidTransport) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(cmd) == 0 || len(cmd) > 64 {
		return nil, fmt.Errorf("HID CMSIS-DAP packet length invalid: %d", len(cmd))
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, errors.New("HID transport closed")
	}

	var outReport [65]byte
	outReport[0] = 0x00 // Report ID 0
	copy(outReport[1:], cmd)
	if err := overlappedIO(ctx, t.handle, outReport[:], true); err != nil {
		return nil, fmt.Errorf("HID write failed: %w", err)
	}
	if cmd[0] == CmdTransferAbort {
		return nil, nil
	}

	var inReport [65]byte
	if err := overlappedIO(ctx, t.handle, inReport[:], false); err != nil {
		return nil, fmt.Errorf("HID read failed: %w", err)
	}
	resp := make([]byte, 64)
	copy(resp, inReport[1:65])
	return resp, nil
}

func overlappedIO(ctx context.Context, h windows.Handle, buf []byte, write bool) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)

	var ov windows.Overlapped
	ov.HEvent = ev
	var done uint32
	if write {
		err = windows.WriteFile(h, buf, &done, &ov)
	} else {
		err = windows.ReadFile(h, buf, &done, &ov)
	}
	if err != nil && !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	if errors.Is(err, windows.ERROR_IO_PENDING) {
		cancelAndWait := func(retErr error) error {
			_ = windows.CancelIoEx(h, &ov)
			// CRITICAL: Wait until Windows finishes touching buf & ov before returning,
			// otherwise the kernel can still DMA/write into freed stack memory!
			var drained uint32
			_ = windows.GetOverlappedResult(h, &ov, &drained, true)
			return retErr
		}

		deadline := time.Now().Add(5 * time.Second)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		for {
			if cerr := ctx.Err(); cerr != nil {
				return cancelAndWait(cerr)
			}
			rem := time.Until(deadline)
			if rem <= 0 {
				return cancelAndWait(errors.New("HID I/O timeout"))
			}
			waitMS := uint32(100)
			if remMS := rem.Milliseconds(); remMS < int64(waitMS) {
				if remMS < 1 {
					waitMS = 1
				} else {
					waitMS = uint32(remMS)
				}
			}
			st, werr := windows.WaitForSingleObject(ev, waitMS)
			if werr != nil {
				return cancelAndWait(werr)
			}
			if st == windows.WAIT_OBJECT_0 {
				break
			}
			if st != uint32(windows.WAIT_TIMEOUT) {
				return cancelAndWait(fmt.Errorf("HID wait failed: 0x%X", st))
			}
		}
		if err := windows.GetOverlappedResult(h, &ov, &done, false); err != nil {
			return err
		}
	}
	return nil
}

func (t *hidTransport) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil
	}
	t.closed = true
	if t.handle != 0 && t.handle != windows.InvalidHandle {
		_ = windows.CloseHandle(t.handle)
		t.handle = windows.InvalidHandle
	}
	if t.acquiredPath != "" {
		releaseUSBPath(t.acquiredPath)
		t.acquiredPath = ""
	}
	return nil
}
