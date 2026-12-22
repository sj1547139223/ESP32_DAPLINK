package transport

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/net/tshttpproxy"
)

var disableSystemProxyOnce sync.Once

// DisableSystemHTTPProxy prevents local Windows system HTTP proxies (e.g. 127.0.0.1:7890)
// from hijacking DERP HTTP-upgrade streams and causing EOF drops or 20s timeouts.
// Set DAPLINK_USE_SYSTEM_PROXY=1 to opt into system proxy forwarding.
func DisableSystemHTTPProxy() {
	disableSystemProxyOnce.Do(func() {
		if strings.TrimSpace(os.Getenv("DAPLINK_USE_SYSTEM_PROXY")) == "1" {
			return
		}
		_ = tshttpproxy.SetProxyFunc(func(*url.URL) (*url.URL, error) {
			return nil, nil
		})
	})
}

// TailcatDialer wraps an official github.com/tailscale/tailcat Client for
// control-plane-free encrypted P2P/DERP connections to an ESP32-S3 probe.
type TailcatDialer struct {
	guard        directPath
	allowRelay   bool
	addr         tailcat.Addr
	port         uint16
	logf         func(format string, args ...any)
	mu           sync.Mutex
	client       *tailcat.Client
	dialFailures int
}

// NewTailcatDialer validates the tc... invite address and prepares a Tailcat client.
func NewTailcatDialer(invite string, port uint16, allowRelay bool, logf, pathLogf func(string, ...any)) (*TailcatDialer, error) {
	DisableSystemHTTPProxy()
	invite = strings.TrimSpace(invite)
	if _, err := tailcat.ParseAddr(tailcat.Addr(invite)); err != nil {
		return nil, fmt.Errorf("invalid tailcat invite: %w", err)
	}
	if port == 0 {
		port = 3240
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if pathLogf == nil {
		pathLogf = logf
	}
	d := &TailcatDialer{addr: tailcat.Addr(invite), port: port, logf: logf, allowRelay: allowRelay}
	d.guard = directPath{
		probe:   func(ctx context.Context) (pathObservation, error) { return probePath(ctx, d.ensureClient()) },
		dialTCP: func(ctx context.Context) (net.Conn, error) { return d.ensureClient().DialTCPPort(ctx, d.port) },
		logf:    pathLogf, interval: 2 * time.Second, timeout: 3 * time.Second,
	}
	return d, nil
}

func (d *TailcatDialer) ensureClient() *tailcat.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil {
		d.client = &tailcat.Client{
			Server: d.addr,
			Logf:   d.logf,
		}
	}
	return d.client
}

// WaitDirect waits for discovery before the operating system's USB/IP attach timeout starts.
func (d *TailcatDialer) WaitDirect(ctx context.Context) error {
	return d.guard.wait(ctx)
}

func (d *TailcatDialer) recordDialResult(c *tailcat.Client, err error) {
	d.mu.Lock()
	if err == nil {
		d.dialFailures = 0
		d.mu.Unlock()
		return
	}
	d.dialFailures++
	var stale *tailcat.Client
	if d.dialFailures >= 3 && d.client == c {
		stale = d.client
		d.client = nil
		d.dialFailures = 0
	}
	d.mu.Unlock()
	if stale != nil {
		d.logf("tailcat: recycling client engine after consecutive dial failures (%v)", err)
		_ = stale.Close()
	}
}

// Dial checks the direct path for every new DAP stream unless relay was explicitly allowed.
func (d *TailcatDialer) Dial(ctx context.Context) (net.Conn, error) {
	if !d.allowRelay {
		dctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		c := d.ensureClient()
		conn, err := d.guard.dial(dctx)
		d.recordDialResult(c, err)
		return conn, err
	}
	c := d.ensureClient()
	pingCtx, cancelPing := context.WithTimeout(ctx, 15*time.Second)
	pingRes, err := c.Ping(pingCtx)
	cancelPing()
	if err != nil {
		d.recordDialResult(c, err)
		return nil, fmt.Errorf("tailcat MEOW handshake failed: %w", err)
	}
	d.logf("tailcat: MEOW handshake succeeded in %v, dialing TCP port %d", pingRes.Latency.Round(time.Millisecond), d.port)
	tcpCtx, cancelTCP := context.WithTimeout(ctx, 15*time.Second)
	conn, err := c.DialTCPPort(tcpCtx, d.port)
	cancelTCP()
	if err != nil {
		d.recordDialResult(c, err)
		return nil, fmt.Errorf("tailcat DialTCPPort(%d) failed: %w", d.port, err)
	}
	d.recordDialResult(c, nil)
	return conn, nil
}

// PathSummary queries DISCO path state and returns a human-readable direct vs DERP summary.
func (d *TailcatDialer) PathSummary(ctx context.Context) (string, error) {
	d.mu.Lock()
	c := d.client
	d.mu.Unlock()
	if c == nil {
		return "disconnected", nil
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	path, err := probePath(pctx, c)
	return path.summary, err
}

func probePath(ctx context.Context, client *tailcat.Client) (pathObservation, error) {
	res, err := client.DiscoPing(ctx)
	if err != nil {
		return pathObservation{}, err
	}
	lat := time.Duration(res.LatencySeconds * float64(time.Second)).Round(time.Millisecond)
	switch {
	case res.DERPRegionID != 0:
		return pathObservation{relayed: true, summary: fmt.Sprintf("DERP relay (region=%d %s) RTT=%v", res.DERPRegionID, res.DERPRegionCode, lat)}, nil
	case res.PeerRelay != "":
		return pathObservation{relayed: true, summary: fmt.Sprintf("peer relay (%s) RTT=%v", res.PeerRelay, lat)}, nil
	case res.Endpoint != "":
		return pathObservation{direct: true, summary: fmt.Sprintf("P2P UDP direct (%s) RTT=%v", res.Endpoint, lat)}, nil
	default:
		return pathObservation{summary: "unverified (no path in DISCO reply)"}, nil
	}
}

// Close tears down the underlying Tailcat WireGuard engine and DERP connection.
func (d *TailcatDialer) Close() error {
	d.mu.Lock()
	c := d.client
	d.client = nil
	d.mu.Unlock()
	if c != nil {
		return c.Close()
	}
	return nil
}
