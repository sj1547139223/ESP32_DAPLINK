//go:build windows

package flashalgo

import "testing"

func TestWindowsProxyParsingAndBypass(t *testing.T) {
	u := parseWindowsProxyServer("127.0.0.1:7890", "https")
	if u == nil || u.String() != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected plain proxy parse: %v", u)
	}
	u2 := parseWindowsProxyServer("http=127.0.0.1:8080;https=127.0.0.1:7890", "https")
	if u2 == nil || u2.String() != "http://127.0.0.1:7890" {
		t.Fatalf("unexpected scheme proxy parse: %v", u2)
	}
	if !shouldBypassWindowsProxy("localhost", "<local>;localhost;127.*") {
		t.Fatalf("expected localhost bypass")
	}
	if !shouldBypassWindowsProxy("127.0.0.1", "<local>;localhost;127.*") {
		t.Fatalf("expected 127.* bypass")
	}
	if !shouldBypassWindowsProxy("intranet", "<local>;*.corp.local") {
		t.Fatalf("expected <local> single-label host bypass")
	}
	if shouldBypassWindowsProxy("sadevicepacksdqaus.blob.core.windows.net", "<local>;localhost;127.*;*.corp.local") {
		t.Fatalf("external Azure Blob host must NOT be bypassed")
	}
}
