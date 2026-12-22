//go:build windows

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const (
	createNewProcessGroup = 0x00000200
	createNoWindow        = 0x08000000
	ctrlBreakEvent        = 1
	driveRemovable        = 2
)

var (
	modKernel32Proc              = syscall.NewLazyDLL("kernel32.dll")
	procGenerateConsoleCtrlEvent = modKernel32Proc.NewProc("GenerateConsoleCtrlEvent")
	procAttachConsole            = modKernel32Proc.NewProc("AttachConsole")
	procFreeConsole              = modKernel32Proc.NewProc("FreeConsole")
	procSetConsoleCtrlHandler    = modKernel32Proc.NewProc("SetConsoleCtrlHandler")
	procGetDriveTypeW            = modKernel32Proc.NewProc("GetDriveTypeW")
	procGetVolumeInformationW    = modKernel32Proc.NewProc("GetVolumeInformationW")

	modShell32        = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteW = modShell32.NewProc("ShellExecuteW")

	modSetupAPI                           = syscall.NewLazyDLL("setupapi.dll")
	procSetupDiGetClassDevsW              = modSetupAPI.NewProc("SetupDiGetClassDevsW")
	procSetupDiEnumDeviceInfo             = modSetupAPI.NewProc("SetupDiEnumDeviceInfo")
	procSetupDiGetDeviceRegistryPropertyW = modSetupAPI.NewProc("SetupDiGetDeviceRegistryPropertyW")
	procSetupDiDestroyDeviceInfoList      = modSetupAPI.NewProc("SetupDiDestroyDeviceInfoList")

	modIPHlpAPI            = syscall.NewLazyDLL("iphlpapi.dll")
	procGetIpForwardTable  = modIPHlpAPI.NewProc("GetIpForwardTable")

	modAdvapi32       = syscall.NewLazyDLL("advapi32.dll")
	procRegEnumValueW = modAdvapi32.NewProc("RegEnumValueW")
)

func regEnumValue(hKey syscall.Handle, index uint32, name *uint16, nameLen *uint32, reserved *uint32, valType *uint32, buf *byte, bufLen *uint32) error {
	r0, _, _ := procRegEnumValueW.Call(
		uintptr(hKey),
		uintptr(index),
		uintptr(unsafe.Pointer(name)),
		uintptr(unsafe.Pointer(nameLen)),
		uintptr(unsafe.Pointer(reserved)),
		uintptr(unsafe.Pointer(valType)),
		uintptr(unsafe.Pointer(buf)),
		uintptr(unsafe.Pointer(bufLen)),
	)
	if r0 != 0 {
		return syscall.Errno(r0)
	}
	return nil
}

type spGuid struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

type spDevInfoData struct {
	CbSize    uint32
	ClassGuid spGuid
	DevInst   uint32
	Reserved  uintptr
}

var (
	// GUID_DEVCLASS_PORTS = {4D36E978-E325-11CE-BFC1-08002BE10318}
	guidDevClassPorts = spGuid{
		Data1: 0x4D36E978,
		Data2: 0xE325,
		Data3: 0x11CE,
		Data4: [8]byte{0xBF, 0xC1, 0x08, 0x00, 0x2B, 0xE1, 0x03, 0x18},
	}
	comPortTagRe = regexp.MustCompile(`(?i)\((COM\d+)\)`)
)

func comSortKey(devID string) int {
	upper := strings.ToUpper(strings.TrimSpace(devID))
	if strings.HasPrefix(upper, "COM") {
		if n, err := strconv.Atoi(upper[3:]); err == nil {
			return n
		}
	}
	return 999999
}

// listWindowsSerialPorts enumerates active COM ports in-process via Win32 SetupAPI
// and HKLM\HARDWARE\DEVICEMAP\SERIALCOMM without spawning any PowerShell or console process.
func listWindowsSerialPorts() []SerialPortInfo {
	byID := make(map[string]string)

	// 1. SetupAPI gives localized FriendlyName such as "USB 串行设备 (COM6)".
	const (
		digcfPresent      = 0x00000002
		spdrpFriendlyName = 0x0000000C
	)
	hDevInfo, _, _ := procSetupDiGetClassDevsW.Call(
		uintptr(unsafe.Pointer(&guidDevClassPorts)),
		0,
		0,
		digcfPresent,
	)
	if hDevInfo != 0 && hDevInfo != ^uintptr(0) {
		defer procSetupDiDestroyDeviceInfoList.Call(hDevInfo)
		var buf [256]uint16
		for idx := uint32(0); idx < 256; idx++ {
			var devData spDevInfoData
			devData.CbSize = uint32(unsafe.Sizeof(devData))
			ok, _, _ := procSetupDiEnumDeviceInfo.Call(
				hDevInfo,
				uintptr(idx),
				uintptr(unsafe.Pointer(&devData)),
			)
			if ok == 0 {
				break
			}
			var regType, reqSize uint32
			propOK, _, _ := procSetupDiGetDeviceRegistryPropertyW.Call(
				hDevInfo,
				uintptr(unsafe.Pointer(&devData)),
				spdrpFriendlyName,
				uintptr(unsafe.Pointer(&regType)),
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(len(buf)*2),
				uintptr(unsafe.Pointer(&reqSize)),
			)
			if propOK == 0 {
				continue
			}
			friendly := strings.TrimSpace(syscall.UTF16ToString(buf[:]))
			if m := comPortTagRe.FindStringSubmatch(friendly); len(m) == 2 {
				id := strings.ToUpper(m[1])
				byID[id] = friendly
			}
		}
	}

	// 2. Merge HKLM\HARDWARE\DEVICEMAP\SERIALCOMM for any virtual serial ports without SetupAPI nodes.
	if keyPath, err := syscall.UTF16PtrFromString(`HARDWARE\DEVICEMAP\SERIALCOMM`); err == nil {
		var hKey syscall.Handle
		if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, keyPath, 0, syscall.KEY_READ, &hKey) == nil {
			defer syscall.RegCloseKey(hKey)
			var valName [256]uint16
			var valData [128]uint16
			for idx := uint32(0); idx < 256; idx++ {
				nameLen := uint32(len(valName))
				dataBytes := uint32(len(valData) * 2)
				var valType uint32
				errno := regEnumValue(
					hKey,
					idx,
					&valName[0],
					&nameLen,
					nil,
					&valType,
					(*byte)(unsafe.Pointer(&valData[0])),
					&dataBytes,
				)
				if errno != nil {
					break
				}
				if valType == syscall.REG_SZ && dataBytes >= 2 {
					portID := strings.ToUpper(strings.TrimSpace(syscall.UTF16ToString(valData[:dataBytes/2])))
					if strings.HasPrefix(portID, "COM") {
						if _, exists := byID[portID]; !exists {
							byID[portID] = portID
						}
					}
				}
			}
		}
	}

	out := make([]SerialPortInfo, 0, len(byID))
	for id, name := range byID {
		out = append(out, SerialPortInfo{DeviceID: id, Name: name})
	}
	sort.Slice(out, func(i, j int) bool {
		ki, kj := comSortKey(out[i].DeviceID), comSortKey(out[j].DeviceID)
		if ki != kj {
			return ki < kj
		}
		return out[i].DeviceID < out[j].DeviceID
	})
	return out
}

// listWindowsDefaultRoutes queries 0.0.0.0/0 IPv4 routes in-process via iphlpapi.dll
// GetIpForwardTable + Go's UTF-16 net.InterfaceByIndex (zero external processes, <1ms).
func listWindowsDefaultRoutes() []RouteInfo {
	var size uint32
	const errorInsufficientBuffer = 122
	r0, _, _ := procGetIpForwardTable.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if r0 != errorInsufficientBuffer || size < 4 {
		return []RouteInfo{}
	}
	buf := make([]byte, size+256)
	size = uint32(len(buf))
	r1, _, _ := procGetIpForwardTable.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
		0,
	)
	if r1 != 0 || size < 4 {
		return []RouteInfo{}
	}

	numEntries := int(binary.LittleEndian.Uint32(buf[0:4]))
	const rowSize = 56 // sizeof(MIB_IPFORWARDROW)
	routes := make([]RouteInfo, 0, 2)
	for i := 0; i < numEntries; i++ {
		off := 4 + i*rowSize
		if off+rowSize > int(size) || off+rowSize > len(buf) {
			break
		}
		dest := binary.LittleEndian.Uint32(buf[off : off+4])
		mask := binary.LittleEndian.Uint32(buf[off+4 : off+8])
		if dest != 0 || mask != 0 {
			continue
		}
		nextHop := net.IPv4(buf[off+12], buf[off+13], buf[off+14], buf[off+15]).String()
		ifIndex := int(binary.LittleEndian.Uint32(buf[off+16 : off+20]))
		metric1 := int(binary.LittleEndian.Uint32(buf[off+36 : off+40]))
		alias := fmt.Sprintf("if#%d", ifIndex)
		if ifc, err := net.InterfaceByIndex(ifIndex); err == nil && ifc != nil && ifc.Name != "" {
			alias = ifc.Name
		}
		routes = append(routes, RouteInfo{
			InterfaceAlias:  alias,
			NextHop:         nextHop,
			RouteMetric:     0,
			InterfaceMetric: metric1,
			IsTUN:           tunHintRe.MatchString(alias),
		})
	}
	sort.Slice(routes, func(i, j int) bool {
		ti := routes[i].RouteMetric + routes[i].InterfaceMetric
		tj := routes[j].RouteMetric + routes[j].InterfaceMetric
		if ti != tj {
			return ti < tj
		}
		return routes[i].InterfaceAlias < routes[j].InterfaceAlias
	})
	return routes
}

// checkWindowsFirewallRule reads Windows Defender Firewall rules directly from HKLM in-process
// (readable by standard users, locale-independent UTF-16, zero PowerShell/netsh subprocesses).
func checkWindowsFirewallRule(bridgePath string) (bool, string) {
	if strings.TrimSpace(bridgePath) == "" {
		return false, ""
	}
	keyPath, err := syscall.UTF16PtrFromString(`SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy\FirewallRules`)
	if err != nil {
		return false, ""
	}
	var hKey syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, keyPath, 0, syscall.KEY_READ, &hKey) != nil {
		return false, ""
	}
	defer syscall.RegCloseKey(hKey)

	nameBuf := make([]uint16, 256)
	dataBuf := make([]uint16, 2048)
	const errorMoreData = syscall.Errno(234)

	for idx := uint32(0); idx < 32768; idx++ {
		nameLen := uint32(len(nameBuf))
		dataBytes := uint32(len(dataBuf) * 2)
		var valType uint32
		errno := regEnumValue(
			hKey,
			idx,
			&nameBuf[0],
			&nameLen,
			nil,
			&valType,
			(*byte)(unsafe.Pointer(&dataBuf[0])),
			&dataBytes,
		)
		if errno == errorMoreData && dataBytes > 0 {
			needed := int(dataBytes/2) + 64
			if needed > len(dataBuf) && needed <= 65536 {
				dataBuf = make([]uint16, needed)
			}
			nameLen = uint32(len(nameBuf))
			dataBytes = uint32(len(dataBuf) * 2)
			errno = regEnumValue(
				hKey,
				idx,
				&nameBuf[0],
				&nameLen,
				nil,
				&valType,
				(*byte)(unsafe.Pointer(&dataBuf[0])),
				&dataBytes,
			)
		}
		if errno != nil {
			break
		}
		if valType != syscall.REG_SZ || dataBytes < 4 {
			continue
		}
		rawRule := syscall.UTF16ToString(dataBuf[:dataBytes/2])
		if ok, ruleName := matchWindowsFirewallRuleValue(rawRule, bridgePath); ok {
			return true, ruleName
		}
	}
	return false, ""
}

func configureBridgeSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNewProcessGroup | createNoWindow,
	}
}

func configureHiddenSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

func sendGracefulBreak(pid int) error {
	// Works both when launched with a console and under -H=windowsgui.
	_, _, _ = procFreeConsole.Call()
	attached, _, _ := procAttachConsole.Call(uintptr(uint32(pid)))
	if attached != 0 {
		_, _, _ = procSetConsoleCtrlHandler.Call(0, 1)
		defer func() {
			_, _, _ = procFreeConsole.Call()
			_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)
		}()
	}
	r, _, err := procGenerateConsoleCtrlEvent.Call(ctrlBreakEvent, uintptr(uint32(pid)))
	if r == 0 {
		return err
	}
	return nil
}

func winGetDriveType(root string) uint32 {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	r, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}

func winGetVolumeLabel(root string) string {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return ""
	}
	buf := make([]uint16, 64)
	r, _, _ := procGetVolumeInformationW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0, 0, 0, 0, 0,
	)
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

func shellExecuteRunAs(file, params, dir string) error {
	return shellExecuteRunAsShow(file, params, dir, 1)
}

func shellExecuteRunAsHidden(file, params, dir string) error {
	return shellExecuteRunAsShow(file, params, dir, 0)
}

func shellExecuteRunAsShow(file, params, dir string, showCmd uintptr) error {
	verbPtr, _ := syscall.UTF16PtrFromString("runas")
	filePtr, err := syscall.UTF16PtrFromString(file)
	if err != nil {
		return err
	}
	paramsPtr, err := syscall.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	dirPtr, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	ret, _, callErr := procShellExecuteW.Call(
		0,
		uintptr(unsafe.Pointer(verbPtr)),
		uintptr(unsafe.Pointer(filePtr)),
		uintptr(unsafe.Pointer(paramsPtr)),
		uintptr(unsafe.Pointer(dirPtr)),
		showCmd,
	)
	if ret <= 32 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return syscall.Errno(ret)
	}
	return nil
}
