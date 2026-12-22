package transport

import (
	"net"
	"testing"
)

func TestParseDiscovery(t *testing.T) {
	src := net.ParseIP("192.0.2.2")
	for _, s := range []string{`{}`, `{"proto":"old","port":3240,"name":"x"}`, `{"proto":"dap-mux-v1","port":3240,"name":"x","ip":"192.0.2.1"}`, `{"proto":"dap-mux-v1","port":3240,"name":"x","id":"broken"}`} {
		if _, ok := ParseDiscovery([]byte(s), src); ok {
			t.Errorf("accepted %s", s)
		}
	}
	p, ok := ParseDiscovery([]byte(`{"proto":"dap-mux-v1","port":3240,"name":"x","id":"AABBCCDDEEFF"}`), src)
	if !ok || p.ID != "aabbccddeeff" || p.IP != "192.0.2.2" {
		t.Fatalf("discovery: %+v", p)
	}
}
