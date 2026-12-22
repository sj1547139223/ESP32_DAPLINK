package main

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/transport"
)

// All accesses run under the backend's single dial permit. A DHCP address
// may move to another board even while the virtual USB device stays mounted.
type discoveryTarget struct {
	id   string
	scan func(context.Context, time.Duration) ([]transport.DiscoveredProbe, error)
	logf func(string, ...any)
}

func (t *discoveryTarget) selectProbe(probes []transport.DiscoveredProbe) (transport.DiscoveredProbe, error) {
	for _, p := range probes {
		if p.ID == "" || (t.id != "" && p.ID != t.id) {
			continue
		}
		t.id = p.ID
		return p, nil
	}
	if t.id != "" {
		return transport.DiscoveredProbe{}, errors.New("bound LAN probe unavailable, waiting for the same device")
	}
	if len(probes) != 0 {
		return transport.DiscoveredProbe{}, errors.New("LAN discovery requires firmware with probe ID; use -lan for a legacy probe")
	}
	return transport.DiscoveredProbe{}, errors.New("no ESP32-S3 DAPLink probe found on LAN yet")
}

func (t *discoveryTarget) dial(ctx context.Context) (net.Conn, error) {
	probes, err := t.scan(ctx, 1600*time.Millisecond)
	if err != nil {
		return nil, err
	}
	p, err := t.selectProbe(probes)
	if err != nil {
		return nil, err
	}
	t.logf("transport: LAN TCP direct -> %s:%d (%s)", p.IP, p.Port, p.Name)
	return transport.DialLAN(ctx, p.IP, p.Port)
}
