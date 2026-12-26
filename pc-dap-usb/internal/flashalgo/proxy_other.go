//go:build !windows

package flashalgo

import (
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)

func resolveSystemProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	h := strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
	if h == "" || h == "localhost" || h == "::1" || h == "127.0.0.1" {
		return nil, nil
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return nil, nil
	}
	if strings.TrimSpace(os.Getenv("DAPLINK_NO_PROXY")) == "1" ||
		strings.TrimSpace(os.Getenv("DAPLINK_USE_SYSTEM_PROXY")) == "0" {
		return nil, nil
	}
	return http.ProxyFromEnvironment(req)
}
