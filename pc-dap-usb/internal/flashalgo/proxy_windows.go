//go:build windows

package flashalgo

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	winRegCurrentUser = syscall.Handle(0x80000001)
	winRegKeyRead     = 0x20019
)

type cachedProxyCheck struct {
	mu        sync.Mutex
	checkedAt time.Time
	addr      string
	reachable bool
}

var localProxyProbe cachedProxyCheck

func resolveSystemProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	if isLoopbackHost(req.URL.Hostname()) {
		return nil, nil
	}
	if strings.TrimSpace(os.Getenv("DAPLINK_NO_PROXY")) == "1" ||
		strings.TrimSpace(os.Getenv("DAPLINK_USE_SYSTEM_PROXY")) == "0" {
		return nil, nil
	}

	// 1. Honor standard HTTP_PROXY / HTTPS_PROXY / ALL_PROXY environment variables first.
	if u, err := http.ProxyFromEnvironment(req); err == nil && u != nil {
		if proxyReachableIfLocal(u) {
			return u, nil
		}
		return nil, nil
	}

	// 2. Fall back to Windows Internet Settings (WinINET registry used by Clash / v2ray / corporate proxies).
	u := readWindowsRegistryProxy(req.URL)
	if u == nil {
		return nil, nil
	}
	if !proxyReachableIfLocal(u) {
		return nil, nil
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || h == "localhost" || h == "::1" || h == "127.0.0.1" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func proxyReachableIfLocal(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	if !isLoopbackHost(host) {
		return true
	}
	addr := u.Host
	if u.Port() == "" {
		if strings.EqualFold(u.Scheme, "https") {
			addr = net.JoinHostPort(host, "443")
		} else {
			addr = net.JoinHostPort(host, "80")
		}
	}
	localProxyProbe.mu.Lock()
	if localProxyProbe.addr == addr && time.Since(localProxyProbe.checkedAt) < 5*time.Second {
		ok := localProxyProbe.reachable
		localProxyProbe.mu.Unlock()
		return ok
	}
	localProxyProbe.mu.Unlock()

	conn, err := net.DialTimeout("tcp", addr, 150*time.Millisecond)
	ok := err == nil
	if conn != nil {
		_ = conn.Close()
	}

	localProxyProbe.mu.Lock()
	localProxyProbe.addr = addr
	localProxyProbe.checkedAt = time.Now()
	localProxyProbe.reachable = ok
	localProxyProbe.mu.Unlock()
	return ok
}

func readWindowsRegistryProxy(target *url.URL) *url.URL {
	subKey, err := syscall.UTF16PtrFromString(`Software\Microsoft\Windows\CurrentVersion\Internet Settings`)
	if err != nil {
		return nil
	}
	var hKey syscall.Handle
	if err := syscall.RegOpenKeyEx(winRegCurrentUser, subKey, 0, winRegKeyRead, &hKey); err != nil {
		return nil
	}
	defer syscall.RegCloseKey(hKey)

	if enabled, ok := regReadDWORD(hKey, "ProxyEnable"); !ok || enabled == 0 {
		return nil
	}
	server, ok := regReadString(hKey, "ProxyServer")
	if !ok || strings.TrimSpace(server) == "" {
		return nil
	}
	if override, ok := regReadString(hKey, "ProxyOverride"); ok && shouldBypassWindowsProxy(target.Hostname(), override) {
		return nil
	}
	return parseWindowsProxyServer(server, target.Scheme)
}

func regReadDWORD(hKey syscall.Handle, name string) (uint32, bool) {
	valName, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return 0, false
	}
	var typ uint32
	var val uint32
	n := uint32(unsafe.Sizeof(val))
	if err := syscall.RegQueryValueEx(hKey, valName, nil, &typ, (*byte)(unsafe.Pointer(&val)), &n); err != nil {
		return 0, false
	}
	if typ != syscall.REG_DWORD {
		return 0, false
	}
	return val, true
}

func regReadString(hKey syscall.Handle, name string) (string, bool) {
	valName, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", false
	}
	var typ uint32
	var n uint32
	if err := syscall.RegQueryValueEx(hKey, valName, nil, &typ, nil, &n); err != nil || n == 0 {
		return "", false
	}
	if typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ {
		return "", false
	}
	buf := make([]uint16, (n+1)/2)
	if err := syscall.RegQueryValueEx(hKey, valName, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &n); err != nil {
		return "", false
	}
	return syscall.UTF16ToString(buf), true
}

func parseWindowsProxyServer(raw, reqScheme string) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	reqScheme = strings.ToLower(strings.TrimSpace(reqScheme))
	selected := ""
	if strings.Contains(raw, "=") {
		var fallback string
		for _, part := range strings.Split(raw, ";") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) != 2 {
				continue
			}
			k := strings.ToLower(strings.TrimSpace(kv[0]))
			v := strings.TrimSpace(kv[1])
			if v == "" {
				continue
			}
			if k == reqScheme {
				selected = v
				break
			}
			if k == "http" && fallback == "" {
				fallback = v
			} else if k == "socks" && fallback == "" {
				fallback = "socks5://" + strings.TrimPrefix(v, "socks5://")
			}
		}
		if selected == "" {
			selected = fallback
		}
	} else {
		selected = raw
	}
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return nil
	}
	if !strings.Contains(selected, "://") {
		selected = "http://" + selected
	}
	u, err := url.Parse(selected)
	if err != nil || u.Host == "" {
		return nil
	}
	return u
}

func shouldBypassWindowsProxy(host, override string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, entry := range strings.Split(override, ";") {
		pat := strings.ToLower(strings.TrimSpace(entry))
		if pat == "" {
			continue
		}
		if pat == "<local>" {
			if !strings.Contains(h, ".") {
				return true
			}
			continue
		}
		if pat == h {
			return true
		}
		if strings.HasPrefix(pat, "*.") && strings.HasSuffix(h, pat[1:]) {
			return true
		}
		if strings.HasSuffix(pat, "*") && strings.HasPrefix(h, strings.TrimSuffix(pat, "*")) {
			return true
		}
	}
	return false
}
