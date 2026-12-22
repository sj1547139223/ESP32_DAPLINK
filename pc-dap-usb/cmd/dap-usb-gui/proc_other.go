//go:build !windows

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

const driveRemovable = 2

func configureBridgeSysProcAttr(cmd *exec.Cmd) {}
func configureHiddenSysProcAttr(cmd *exec.Cmd) {}

func sendGracefulBreak(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGINT)
}

func winGetDriveType(string) uint32    { return 0 }
func winGetVolumeLabel(string) string  { return "" }
func shellExecuteRunAs(string, string, string) error {
	return errors.New("仅支持在 Windows 上执行 UAC 提权操作")
}
func shellExecuteRunAsHidden(string, string, string) error {
	return errors.New("仅支持在 Windows 上执行 UAC 提权操作")
}
func listWindowsSerialPorts() []SerialPortInfo             { return nil }
func listWindowsDefaultRoutes() []RouteInfo                { return nil }
func checkWindowsFirewallRule(string) (bool, string)       { return false, "" }
