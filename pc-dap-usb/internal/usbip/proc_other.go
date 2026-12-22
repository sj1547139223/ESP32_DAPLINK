//go:build !windows

package usbip

import (
	"context"
	"errors"
	"os/exec"
)

func hideConsoleWindow(cmd *exec.Cmd) {}

func runElevatedInstallerWait(context.Context, string, string) error {
	return errors.New("Windows UAC installer only supported on Windows")
}

func readUninstallUSBIPPaths() []string { return nil }
