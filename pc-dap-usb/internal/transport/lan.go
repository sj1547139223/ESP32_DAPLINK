package transport

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"time"
)

const DiscoverUDPPort = 3249

// DiscoveredProbe describes an ESP32-S3 DAPLink found on the local LAN.
type DiscoveredProbe struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	IP           string `json:"ip"`
	Port         uint16 `json:"port"`
	Proto        string `json:"proto"`
	TailcatReady bool   `json:"tailcat_ready"`
}

func ParseDiscovery(data []byte, source net.IP) (DiscoveredProbe, bool) {
	var p DiscoveredProbe
	if err := json.Unmarshal(data, &p); err != nil || p.Proto != "dap-mux-v1" || p.Name == "" || p.Port == 0 || source.To4() == nil {
		return DiscoveredProbe{}, false
	}
	if p.ID != "" {
		id, err := hex.DecodeString(p.ID)
		if err != nil || len(id) != 6 {
			return DiscoveredProbe{}, false
		}
		p.ID = hex.EncodeToString(id)
	}
	if p.IP != "" && !source.Equal(net.ParseIP(p.IP)) {
		return DiscoveredProbe{}, false
	}
	p.IP = source.String()
	return p, true
}

// DialLAN connects directly to an ESP32-S3 DAP-MUX TCP server on the local network.
func DialLAN(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if port == 0 {
		port = 3240
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 10 * time.Second,
	}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)))
}

// DiscoverLAN broadcasts a UDP discovery probe on port 3249 and collects responses until timeout.
func DiscoverLAN(ctx context.Context, timeout time.Duration) ([]DiscoveredProbe, error) {
	if timeout <= 0 {
		timeout = 1200 * time.Millisecond
	}
	pc, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		return nil, err
	}
	defer pc.Close()

	bcastTargets := collectBroadcastAddrs(DiscoverUDPPort)
	query := []byte("DAPLINK_DISCOVER?")
	sendBurst := func() {
		for _, dst := range bcastTargets {
			_, _ = pc.WriteTo(query, dst)
		}
	}
	sendBurst()

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	seen := make(map[string]bool)
	var out []DiscoveredProbe
	buf := make([]byte, 1024)
	burstsSent := 1
	nextBurst := time.Now().Add(250 * time.Millisecond)
	for {
		now := time.Now()
		if !now.Before(deadline) {
			break
		}
		if burstsSent < 3 && !now.Before(nextBurst) {
			sendBurst()
			burstsSent++
			nextBurst = now.Add(250 * time.Millisecond)
		}
		readLimit := deadline
		if burstsSent < 3 && nextBurst.Before(readLimit) {
			readLimit = nextBurst
		}
		_ = pc.SetReadDeadline(readLimit)
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			break
		}
		ua, ok := addr.(*net.UDPAddr)
		if !ok {
			continue
		}
		probe, ok := ParseDiscovery(buf[:n], ua.IP)
		if !ok {
			continue
		}
		key := fmt.Sprintf("%s:%d", probe.IP, probe.Port)
		if !seen[key] {
			seen[key] = true
			out = append(out, probe)
		}
	}
	return out, nil
}

func collectBroadcastAddrs(port int) []*net.UDPAddr {
	seen := map[string]bool{
		net.IPv4bcast.String(): true,
	}
	targets := []*net.UDPAddr{{IP: net.IPv4bcast, Port: port}}

	ifaces, err := net.Interfaces()
	if err != nil {
		return targets
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || len(ipNet.Mask) != 4 {
				continue
			}
			bcast := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				bcast[i] = ip4[i] | ^ipNet.Mask[i]
			}
			key := bcast.String()
			if !seen[key] {
				seen[key] = true
				targets = append(targets, &net.UDPAddr{IP: bcast, Port: port})
			}
		}
	}
	return targets
}
