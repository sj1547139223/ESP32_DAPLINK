package transport

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

func TestDirectPathAdmissionAndLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, peer := net.Pipe()
		defer peer.Close()
		// A relay between direct samples invalidates the first one. The final
		// relay arrives on the next monitor tick, after TCP setup is confirmed.
		samples := []bool{true, false, true, true, true, false}
		calls := 0
		path := directPath{interval: 2 * time.Second, timeout: 3 * time.Second, logf: t.Logf,
			probe: func(context.Context) (pathObservation, error) {
				direct := samples[calls]
				calls++
				return pathObservation{direct: direct, summary: "test observation"}, nil
			},
			dialTCP: func(context.Context) (net.Conn, error) {
				if calls != 4 {
					t.Fatalf("opened TCP after %d probes, want 4", calls)
				}
				return client, nil
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		conn, err := path.dial(ctx)
		cancel() // USB/IP cancels its IMPORT context immediately after connection.
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		written := make(chan error, 1)
		go func() { _, err := conn.Write([]byte{42}); written <- err }()
		var b [1]byte
		if _, err := io.ReadFull(peer, b[:]); err != nil || b[0] != 42 {
			t.Fatalf("initial transfer %v, %v", b, err)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Read(b[:]); !errors.Is(err, io.EOF) {
			t.Fatalf("after relay, peer read = %v", err)
		}
		if _, err := conn.Write(b[:]); err == nil {
			t.Fatal("wrote after relay observation")
		}
		if calls != len(samples) {
			t.Fatalf("got %d probes", calls)
		}
	})
}

func TestDirectPathUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		p := directPath{interval: 2 * time.Second, timeout: 3 * time.Second, logf: t.Logf,
			probe:   func(ctx context.Context) (pathObservation, error) { <-ctx.Done(); return pathObservation{}, ctx.Err() },
			dialTCP: func(context.Context) (net.Conn, error) { t.Fatal("TCP dialed without direct UDP"); return nil, nil },
		}
		if conn, err := p.dial(ctx); conn != nil || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, %v", conn, err)
		}
	})
}

func TestDirectLostDuringOrAfterTCPSetup(t *testing.T) {
	for _, duringSetup := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			calls := 0
			p := directPath{interval: 2 * time.Second, timeout: 3 * time.Second, logf: t.Logf,
				probe: func(ctx context.Context) (pathObservation, error) {
					calls++
					if duringSetup && calls == 3 {
						return pathObservation{summary: "peer relay"}, nil
					}
					if calls > 3 {
						<-ctx.Done()
						return pathObservation{}, ctx.Err()
					}
					return pathObservation{direct: true, summary: "direct"}, nil
				},
				dialTCP: func(context.Context) (net.Conn, error) { return client, nil },
			}
			conn, err := p.dial(context.Background())
			if duringSetup {
				if err == nil || conn != nil {
					t.Fatalf("accepted non-direct after TCP setup: %v, %v", conn, err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
			}
			var buf [1]byte
			if _, err := peer.Read(buf[:]); !errors.Is(err, io.EOF) {
				t.Fatalf("expected peer close, got %v", err)
			}
		})
	}
}
