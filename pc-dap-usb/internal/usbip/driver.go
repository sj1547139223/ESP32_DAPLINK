package usbip

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	wingetUSBIPWin2ID      = "vadimgrn.usbip-win2"
	githubLatestReleaseURL = "https://api.github.com/repos/vadimgrn/usbip-win2/releases/latest"
)

// DriverEnsureOptions controls automatic usbip-win2 installation and update behavior.
type DriverEnsureOptions struct {
	ExplicitBin string
	AutoInstall bool
	ForceUpdate bool
	Logf        func(format string, args ...any)
}

// EnsureUSBIPBinary locates a usable usbip CLI, and on Windows optionally installs
// or updates vadimgrn/usbip-win2 automatically when missing or requested.
func EnsureUSBIPBinary(ctx context.Context, opts DriverEnsureOptions) (string, error) {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if strings.TrimSpace(opts.ExplicitBin) != "" && !opts.ForceUpdate {
		return FindUSBIPBinary(opts.ExplicitBin)
	}

	if runtime.GOOS != "windows" {
		return FindUSBIPBinary(opts.ExplicitBin)
	}

	existing, err := FindUSBIPBinary("")
	if err == nil && !opts.ForceUpdate {
		return existing, nil
	}

	if err != nil && !opts.AutoInstall && !opts.ForceUpdate {
		return "", err
	}

	alreadyInstalled := (err == nil)
	if opts.ForceUpdate && alreadyInstalled {
		logf("checking/updating usbip-win2 driver (current: %s)...", existing)
	} else {
		logf("usbip-win2 driver not found; starting automatic installation...")
	}

	if installErr := installOrUpdateUSBIPWin2(ctx, alreadyInstalled, logf); installErr != nil {
		return "", fmt.Errorf("automatic usbip-win2 setup failed: %w", installErr)
	}

	bin, findErr := FindUSBIPBinary("")
	if findErr != nil {
		return "", fmt.Errorf("usbip-win2 installer finished, but usbip.exe was not found yet (%w)", findErr)
	}
	logf("usbip-win2 ready: %s", bin)
	return bin, nil
}

func installOrUpdateUSBIPWin2(ctx context.Context, alreadyInstalled bool, logf func(string, ...any)) error {
	// Strategy 1: winget (built into Windows 10/11, verifies SHA256 and handles upgrades cleanly).
	if winget, err := exec.LookPath("winget.exe"); err == nil {
		action := "install"
		if alreadyInstalled {
			action = "upgrade"
		}
		args := []string{
			action, "-e", "--id", wingetUSBIPWin2ID,
			"--accept-package-agreements", "--accept-source-agreements",
			"--disable-interactivity",
		}
		logf("running: winget %s -e --id %s", action, wingetUSBIPWin2ID)
		cmd := exec.CommandContext(ctx, winget, args...)
		hideConsoleWindow(cmd)
		out, runErr := cmd.CombinedOutput()
		text := strings.TrimSpace(string(out))
		if runErr == nil {
			if text != "" {
				logf("winget %s completed", action)
			}
			return nil
		}
		// winget returns exit code -1978335189 (0x8A15002B) when already up to date.
		low := strings.ToLower(text)
		if strings.Contains(low, "no applicable update") ||
			strings.Contains(low, "already installed") ||
			strings.Contains(text, "找不到可用的升级") ||
			strings.Contains(text, "已安装现有包") {
			logf("usbip-win2 is already up to date")
			return nil
		}
		logf("winget %s did not succeed (%v); falling back to GitHub release installer", action, runErr)
	}

	// Strategy 2: Direct download of official Inno Setup installer from GitHub Releases.
	return installUSBIPWin2FromGitHub(ctx, logf)
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

func installUSBIPWin2FromGitHub(ctx context.Context, logf func(string, ...any)) error {
	httpClient := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, githubLatestReleaseURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "esp32-daplink-pc-dap-usb")

	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fetch GitHub release metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub API returned HTTP %d", resp.StatusCode)
	}

	var rel ghRelease
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return fmt.Errorf("parse release metadata: %w", err)
	}

	archTag := "x64"
	if runtime.GOARCH == "arm64" {
		archTag = "arm64"
	}
	var assetURL, assetName string
	for _, a := range rel.Assets {
		low := strings.ToLower(a.Name)
		if strings.HasSuffix(low, ".exe") && strings.Contains(low, archTag) {
			assetURL = a.BrowserDownloadURL
			assetName = a.Name
			break
		}
	}
	if assetURL == "" {
		return fmt.Errorf("no Windows %s installer asset found in release %s", archTag, rel.TagName)
	}

	tmpPath := filepath.Join(os.TempDir(), assetName)
	logf("downloading %s (%s)...", assetName, rel.TagName)
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return err
	}
	dlReq.Header.Set("User-Agent", "esp32-daplink-pc-dap-usb")
	dlResp, err := httpClient.Do(dlReq)
	if err != nil {
		return fmt.Errorf("download installer: %w", err)
	}
	defer dlResp.Body.Close()
	if dlResp.StatusCode != http.StatusOK {
		return fmt.Errorf("installer download returned HTTP %d", dlResp.StatusCode)
	}

	f, err := os.Create(tmpPath)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, dlResp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	defer os.Remove(tmpPath)

	// Launch Inno Setup installer elevated with /SILENT /NORESTART via Win32 ShellExecuteExW (zero PowerShell popup).
	logf("launching elevated installer %s (please accept the Windows UAC prompt)...", assetName)
	if err := runElevatedInstallerWait(ctx, tmpPath, "/SILENT /NORESTART"); err != nil {
		return fmt.Errorf("elevated installer failed: %w", err)
	}
	return nil
}

// standardWindowsUSBIPPaths returns standard Program Files paths without spawning any subprocess.
func standardWindowsUSBIPPaths() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	pf := os.Getenv("ProgramFiles")
	if pf == "" {
		pf = `C:\Program Files`
	}
	return []string{
		filepath.Join(pf, "USBip", "usbip.exe"),
		filepath.Join(pf, "USBIP", "usbip.exe"),
		filepath.Join(pf, "usbip-win2", "usbip.exe"),
	}
}

// discoverWindowsRegistryUSBIP queries the Windows uninstall registry directly via Win32 APIs
// (zero subprocesses, zero console popups) only when usbip.exe is not in standard locations.
func discoverWindowsRegistryUSBIP() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	return readUninstallUSBIPPaths()
}
