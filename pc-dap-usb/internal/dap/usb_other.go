//go:build !windows

package dap

import (
	"context"
	"errors"
)

// ListUSBProbes returns local USB CMSIS-DAP probes (non-Windows stub; remote/virtual USB/IP works cross-platform).
func ListUSBProbes() ([]ProbeInfo, error) {
	return []ProbeInfo{}, nil
}

// ListUSBProbesEx returns local USB CMSIS-DAP probes without active probing when probeDAPInfo is false.
func ListUSBProbesEx(probeDAPInfo bool) ([]ProbeInfo, error) {
	return []ProbeInfo{}, nil
}

// OpenUSBProbe returns an unsupported error on non-Windows platforms unless extended with hidraw/usbfs.
func OpenUSBProbe(ctx context.Context, selector string) (Transport, error) {
	return nil, errors.New("当前平台暂未内置直接物理 USB 枚举，请使用远程直连 (-tailcat / -lan / -discover)")
}
