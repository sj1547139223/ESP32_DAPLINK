package usbip

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// FindUSBIPBinary locates usbip.exe (Windows usbip-win2/usbip-win) or usbip (Linux vhci-hcd).
// If overridePath is non-empty, it is checked first.
func FindUSBIPBinary(overridePath ...string) (string, error) {
	if len(overridePath) > 0 && strings.TrimSpace(overridePath[0]) != "" {
		p := strings.TrimSpace(overridePath[0])
		if resolved, err := exec.LookPath(p); err == nil {
			return resolved, nil
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("configured usbip binary not found: %s", p)
	}
	if envBin := strings.TrimSpace(os.Getenv("USBIP_BIN")); envBin != "" {
		if st, err := os.Stat(envBin); err == nil && !st.IsDir() {
			return envBin, nil
		}
	}

	candidates := []string{"usbip"}
	if runtime.GOOS == "windows" {
		candidates = []string{"usbip.exe"}
		candidates = append(candidates, standardWindowsUSBIPPaths()...)
		if exePath, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Join(filepath.Dir(exePath), "usbip.exe"))
		}
	}
	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path, nil
		}
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c, nil
		}
	}
	if runtime.GOOS == "windows" {
		for _, c := range discoverWindowsRegistryUSBIP() {
			if st, err := os.Stat(c); err == nil && !st.IsDir() {
				return c, nil
			}
		}
		return "", fmt.Errorf("usbip.exe not found; install usbip-win2 (winget install -e --id vadimgrn.usbip-win2) or pass -usbip-bin <path>")
	}
	return "", fmt.Errorf("usbip binary not found; install linux-tools/usbip and load vhci-hcd")
}

var portNumRe = regexp.MustCompile(`(?i)(?:port\s*[:=]?\s*|successfully attached to port\s+)(\d+)`)

// AttachHandle represents an active virtual USB attachment.
// It supports both usbip-win2 / Linux usbip (attach exits immediately and returns a port
// for later `usbip detach -p <port>`) and legacy usbip-win 0.3.x (attach stays running
// in the foreground until terminated).
type AttachHandle struct {
	Bin        string
	Port       string
	Output     string
	Foreground bool
	cmd        *exec.Cmd
	doneCh     chan error
}

// Close cleanly detaches the virtual USB device (terminating the foreground attach
// process if applicable, and calling `usbip detach -p <port>` when a port is known).
func (h *AttachHandle) Close() error {
	if h == nil {
		return nil
	}
	var firstErr error
	if h.Port != "" && !h.Foreground {
		if err := DetachDeviceWithBin(h.Bin, h.Port); err != nil {
			firstErr = err
		}
	}
	if h.cmd != nil && h.cmd.Process != nil {
		_ = h.cmd.Process.Kill()
		if h.doneCh != nil {
			select {
			case <-h.doneCh:
			case <-time.After(2 * time.Second):
			}
		}
	}
	return firstErr
}

func attachWin2(ctx context.Context, bin, host, busID string) (*AttachHandle, error) {
	cmd := exec.CommandContext(ctx, bin, "attach", "-r", host, "-b", busID, "--once", "--terse")
	hideConsoleWindow(cmd)
	out, err := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("usbip-win2 attach failed: %w (%s)", err, text)
	}
	port, err := strconv.ParseUint(text, 10, 8)
	if err != nil || port == 0 {
		return nil, fmt.Errorf("usbip-win2 did not return a valid port: %q", text)
	}
	return &AttachHandle{Bin: bin, Port: strconv.FormatUint(port, 10), Output: "port " + text}, nil
}

// StartAttach supports one-shot usbip-win2 imports, Linux USB/IP clients and
// foreground-streaming usbip-win 0.3.x clients.
func StartAttach(ctx context.Context, usbipBin, host, busID string) (*AttachHandle, error) {
	bin, err := FindUSBIPBinary(usbipBin)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		helpCmd := exec.CommandContext(ctx, bin, "attach", "--help")
		hideConsoleWindow(helpCmd)
		help, helpErr := helpCmd.CombinedOutput()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		options := string(help)
		if helpErr == nil && strings.Contains(options, "--once") && strings.Contains(options, "--terse") {
			return attachWin2(ctx, bin, host, busID)
		}
	}
	cmd := exec.Command(bin, "attach", "-r", host, "-b", busID)
	hideConsoleWindow(cmd)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		if runtime.GOOS == "windows" && strings.Contains(strings.ToLower(err.Error()), "not supported") {
			return nil, fmt.Errorf("failed to launch %s (%w); run terminal as Administrator or install usbip-win2", bin, err)
		}
		return nil, fmt.Errorf("failed to launch %s: %w", bin, err)
	}

	var mu sync.Mutex
	var lines []string
	lineCh := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			l := strings.TrimSpace(sc.Text())
			if l == "" {
				continue
			}
			mu.Lock()
			lines = append(lines, l)
			mu.Unlock()
			select {
			case lineCh <- l:
			default:
			}
		}
	}()

	doneCh := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		doneCh <- err
	}()

	collectText := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.TrimSpace(strings.Join(lines, " | "))
	}

	// Wait up to 3 seconds for Linux attach to exit, or for usbip-win 0.3.x
	// foreground client to confirm attachment / remain healthy.
	fgTimer := time.NewTimer(3 * time.Second)
	defer fgTimer.Stop()

	for {
		select {
		case waitErr := <-doneCh:
			text := collectText()
			if waitErr != nil {
				return nil, fmt.Errorf("usbip attach failed: %w (%s)", waitErr, text)
			}
			port := ""
			if m := portNumRe.FindStringSubmatch(text); len(m) >= 2 {
				port = m[1]
			}
			return &AttachHandle{Bin: bin, Port: port, Output: text, Foreground: false}, nil

		case l := <-lineCh:
			low := strings.ToLower(l)
			if strings.Contains(low, "attached") || strings.Contains(low, "succes") {
				port := ""
				if m := portNumRe.FindStringSubmatch(l); len(m) >= 2 {
					port = m[1]
				}
				// Give immediate-exit clients time to exit before treating them as foreground.
				select {
				case waitErr := <-doneCh:
					text := collectText()
					if waitErr != nil {
						return nil, fmt.Errorf("usbip attach failed: %w (%s)", waitErr, text)
					}
					if port == "" {
						if m := portNumRe.FindStringSubmatch(text); len(m) >= 2 {
							port = m[1]
						}
					}
					return &AttachHandle{Bin: bin, Port: port, Output: text, Foreground: false}, nil
				case <-time.After(400 * time.Millisecond):
					return &AttachHandle{
						Bin:        bin,
						Port:       port,
						Output:     collectText(),
						Foreground: true,
						cmd:        cmd,
						doneCh:     doneCh,
					}, nil
				}
			}

		case <-fgTimer.C:
			return &AttachHandle{
				Bin:        bin,
				Output:     collectText(),
				Foreground: true,
				cmd:        cmd,
				doneCh:     doneCh,
			}, nil

		case <-ctx.Done():
			_ = cmd.Process.Kill()
			return nil, ctx.Err()
		}
	}
}

// AttachDevice invokes the OS USB/IP client to attach the virtual device at host:busID.
// Returns the assigned virtual port string (if parsed from stdout) for clean DetachDevice.
func AttachDevice(ctx context.Context, host, busID string) (string, string, error) {
	return AttachDeviceWithBin(ctx, "", host, busID)
}

// AttachDeviceWithBin invokes the specified (or auto-detected) USB/IP binary to attach host:busID.
func AttachDeviceWithBin(ctx context.Context, usbipBin, host, busID string) (string, string, error) {
	h, err := StartAttach(ctx, usbipBin, host, busID)
	if err != nil {
		return "", "", err
	}
	return h.Port, h.Output, nil
}

// DetachDevice detaches a previously attached USB/IP virtual port cleanly.
func DetachDevice(port string) error {
	return DetachDeviceWithBin("", port)
}

// DetachDeviceWithBin detaches a previously attached USB/IP virtual port cleanly using usbipBin.
func DetachDeviceWithBin(usbipBin, port string) error {
	if port == "" {
		return nil
	}
	bin, err := FindUSBIPBinary(usbipBin)
	if err != nil {
		return err
	}
	cmd := exec.Command(bin, "detach", "-p", port)
	hideConsoleWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("usbip detach -p %s failed: %w (%s)", port, err, strings.TrimSpace(string(out)))
	}
	return nil
}
