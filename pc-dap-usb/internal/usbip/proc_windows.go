//go:build windows

package usbip

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	createNoWindow        = 0x08000000
	seeMaskNoCloseProcess = 0x00000040
	swHide                = 0
)

var (
	modShell32USBIP      = syscall.NewLazyDLL("shell32.dll")
	procShellExecuteExW  = modShell32USBIP.NewProc("ShellExecuteExW")
)

type shellExecuteInfoW struct {
	CbSize       uint32
	FMask        uint32
	Hwnd         uintptr
	LpVerb       *uint16
	LpFile       *uint16
	LpParameters *uint16
	LpDirectory  *uint16
	NShow        int32
	HInstApp     uintptr
	LpIDList     uintptr
	LpClass      *uint16
	HkeyClass    syscall.Handle
	DwHotKey     uint32
	HIconOrMon   syscall.Handle
	HProcess     syscall.Handle
}

func hideConsoleWindow(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}
}

func runElevatedInstallerWait(ctx context.Context, exePath, params string) error {
	verbPtr, _ := syscall.UTF16PtrFromString("runas")
	filePtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		return err
	}
	paramsPtr, err := syscall.UTF16PtrFromString(params)
	if err != nil {
		return err
	}
	sei := shellExecuteInfoW{
		FMask:        seeMaskNoCloseProcess,
		LpVerb:       verbPtr,
		LpFile:       filePtr,
		LpParameters: paramsPtr,
		NShow:        swHide,
	}
	sei.CbSize = uint32(unsafe.Sizeof(sei))
	ok, _, callErr := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if ok == 0 {
		if callErr != nil && callErr != syscall.Errno(0) {
			return callErr
		}
		return fmt.Errorf("ShellExecuteExW failed")
	}
	if sei.HProcess == 0 {
		return nil
	}
	defer syscall.CloseHandle(sei.HProcess)

	for {
		if err := ctx.Err(); err != nil {
			_ = syscall.TerminateProcess(sei.HProcess, 1)
			return err
		}
		ev, werr := syscall.WaitForSingleObject(sei.HProcess, 150)
		if werr != nil {
			return werr
		}
		if ev == syscall.WAIT_OBJECT_0 {
			break
		}
	}
	var exitCode uint32
	if err := syscall.GetExitCodeProcess(sei.HProcess, &exitCode); err != nil {
		return err
	}
	if exitCode != 0 {
		return fmt.Errorf("installer exited with code %d", exitCode)
	}
	return nil
}

func readUninstallUSBIPPaths() []string {
	var out []string
	rootName, err := syscall.UTF16PtrFromString(`SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`)
	if err != nil {
		return nil
	}
	var hRoot syscall.Handle
	if syscall.RegOpenKeyEx(syscall.HKEY_LOCAL_MACHINE, rootName, 0, syscall.KEY_READ, &hRoot) != nil {
		return nil
	}
	defer syscall.RegCloseKey(hRoot)

	dispValName, _ := syscall.UTF16PtrFromString("DisplayName")
	locValName, _ := syscall.UTF16PtrFromString("InstallLocation")
	var subBuf [256]uint16
	var strBuf [512]uint16

	for idx := uint32(0); idx < 4096; idx++ {
		subLen := uint32(len(subBuf))
		if syscall.RegEnumKeyEx(hRoot, idx, &subBuf[0], &subLen, nil, nil, nil, nil) != nil {
			break
		}
		var hSub syscall.Handle
		if syscall.RegOpenKeyEx(hRoot, &subBuf[0], 0, syscall.KEY_READ, &hSub) != nil {
			continue
		}
		var vType uint32
		bLen := uint32(len(strBuf) * 2)
		var disp string
		if syscall.RegQueryValueEx(hSub, dispValName, nil, &vType, (*byte)(unsafe.Pointer(&strBuf[0])), &bLen) == nil &&
			(vType == syscall.REG_SZ || vType == syscall.REG_EXPAND_SZ) && bLen >= 2 {
			disp = syscall.UTF16ToString(strBuf[:bLen/2])
		}
		if strings.Contains(strings.ToLower(disp), "usbip") {
			bLen = uint32(len(strBuf) * 2)
			if syscall.RegQueryValueEx(hSub, locValName, nil, &vType, (*byte)(unsafe.Pointer(&strBuf[0])), &bLen) == nil &&
				(vType == syscall.REG_SZ || vType == syscall.REG_EXPAND_SZ) && bLen >= 2 {
				dir := strings.TrimSpace(syscall.UTF16ToString(strBuf[:bLen/2]))
				if dir != "" {
					out = append(out, filepath.Join(dir, "usbip.exe"))
				}
			}
		}
		syscall.RegCloseKey(hSub)
	}
	return out
}
