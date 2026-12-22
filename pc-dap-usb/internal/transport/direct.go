package transport

import (
	"context"
	"fmt"
	"net"
	"time"
)

// directPath admits a TCP stream based on repeated DISCO observations. The
// upstream selects the actual WireGuard route independently for each send.
type directPath struct {
	probe             func(context.Context) (pathObservation, error)
	dialTCP           func(context.Context) (net.Conn, error)
	logf              func(string, ...any)
	interval, timeout time.Duration
}

type pathObservation struct {
	direct, relayed bool
	summary         string
}

// A probe on a trusted direct path is a single UDP packet without retransmission,
// so one lost packet times it out. Only an observed relay is proof of fallback.
const maxMissedProbes = 3

func (p *directPath) grace() time.Duration {
	return maxMissedProbes * (p.interval + p.timeout)
}

func (p *directPath) sample(ctx context.Context) pathObservation {
	probeCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	path, err := p.probe(probeCtx)
	if err == nil {
		err = probeCtx.Err()
	}
	if err != nil {
		return pathObservation{summary: fmt.Sprintf("unverified (%v)", err)}
	}
	return path
}

func (p *directPath) wait(ctx context.Context) error {
	var last pathObservation
	consecutive := 0
	var lastLog time.Time
	for ctx.Err() == nil {
		last = p.sample(ctx)
		if time.Since(lastLog) >= 15*time.Second {
			p.logf("tailcat: waiting for direct UDP, probe reports %s", last.summary)
			lastLog = time.Now()
		}
		if last.direct {
			consecutive++
			if consecutive == 2 {
				return ctx.Err()
			}
		} else {
			consecutive = 0
		}
		select {
		case <-ctx.Done():
		case <-time.After(p.interval):
		}
	}
	return fmt.Errorf("waiting for two consecutive direct UDP probes (last path: %s): %w", last.summary, ctx.Err())
}

func (p *directPath) dial(ctx context.Context) (net.Conn, error) {
	if err := p.wait(ctx); err != nil {
		return nil, err
	}
	conn, err := p.dialTCP(ctx)
	if err != nil {
		return nil, err
	}
	// TCP setup can take longer than the period between observations. Recheck
	// before exposing the stream to HELLO, DAP commands, or CDC UART writes.
	path := p.sample(ctx)
	if !path.direct {
		conn.Close()
		return nil, fmt.Errorf("direct UDP lost during TCP setup: %s", path.summary)
	}
	life, cancel := context.WithCancel(context.Background())
	guarded := &directConn{Conn: conn, cancel: cancel}
	expires := time.Now().Add(p.grace())
	if err := conn.SetDeadline(expires); err != nil {
		guarded.Close()
		return nil, err
	}
	p.logf("tailcat path: %s", path.summary)
	go p.watch(life, guarded, expires)
	return guarded, nil
}

// A stream deadline also bounds pending or new I/O if the probe stalls. A
// later successful observation cannot reactivate a stream whose deadline passed.
func (p *directPath) watch(ctx context.Context, conn *directConn, expires time.Time) {
	lastLog := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(p.interval):
		}
		path := p.sample(ctx)
		if ctx.Err() != nil {
			return
		}
		if path.relayed {
			conn.Close()
			p.logf("tailcat: closed DAP stream after path probe: %s", path.summary)
			return
		}
		now := time.Now()
		if !now.Before(expires) {
			conn.Close()
			p.logf("tailcat: closed DAP stream after the last direct observation expired: %s", path.summary)
			return
		}
		if !path.direct {
			p.logf("tailcat: no direct probe answer, keeping DAP stream: %s", path.summary)
			continue
		}
		expires = now.Add(p.grace())
		if err := conn.SetDeadline(expires); err != nil {
			conn.Close()
			p.logf("tailcat: closed DAP stream after deadline error: %v", err)
			return
		}
		if time.Since(lastLog) >= 15*time.Second {
			p.logf("tailcat path: %s", path.summary)
			lastLog = time.Now()
		}
	}
}

type directConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *directConn) Close() error {
	c.cancel()
	return c.Conn.Close()
}
