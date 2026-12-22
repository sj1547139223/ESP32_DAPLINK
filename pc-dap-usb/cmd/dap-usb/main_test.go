package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/mux"
)

// mockLostResponse accepts one DAP frame completely, then loses its reply.
func mockLostResponse(t *testing.T, want []byte) *mux.Client {
	t.Helper()
	client, peer := net.Pipe()
	go func() {
		defer peer.Close()
		var h [mux.HeaderSize]byte
		if _, err := io.ReadFull(peer, h[:]); err != nil {
			t.Error(err)
			return
		}
		body := make([]byte, binary.LittleEndian.Uint16(h[4:6]))
		if _, err := io.ReadFull(peer, body); err != nil {
			t.Error(err)
			return
		}
		if h[2] != mux.ChDAP || !bytes.Equal(body, want) {
			t.Errorf("unexpected DAP frame: %x", body)
		}
	}()
	return mux.NewClient(client)
}

func TestUncertainDAPIsNotReplayed(t *testing.T) {
	for _, cmd := range [][]byte{{0x05, 0, 1}, {0x06, 0, 0}, {0x7f, 1, 0}, {0xff}, {0x00}} {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		dialErr := errors.New("direct path unavailable")
		attempts := 0
		backend := newManagedBackend(func(context.Context) (net.Conn, error) { attempts++; return nil, dialErr }, mux.HelloConfig{}, t.Logf)
		backend.client = mockLostResponse(t, cmd)
		_, err := backend.ExecDAP(ctx, cmd)
		if err == nil || attempts != 0 {
			t.Fatalf("command %x: result %v, redials %d", cmd, err, attempts)
		}
		// A newly submitted command can reconnect and receives the actual dial error.
		if _, err := backend.ExecDAP(ctx, []byte{0, 4}); !errors.Is(err, dialErr) || attempts != 1 {
			t.Fatalf("next command: %v, redials %d", err, attempts)
		}
		cancel()
	}
}

func TestReadOnlyRetryReportsReconnectError(t *testing.T) {
	cmd := []byte{0x00, 4}
	dialErr := errors.New("new handshake rejected")
	attempts := 0
	backend := newManagedBackend(func(context.Context) (net.Conn, error) { attempts++; return nil, dialErr }, mux.HelloConfig{}, t.Logf)
	backend.client = mockLostResponse(t, cmd)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := backend.ExecDAP(ctx, cmd); !errors.Is(err, dialErr) || attempts != 1 {
		t.Fatalf("result %v, redials %d", err, attempts)
	}
}

func TestPipelinedBatchAndSupersededInfoAreNotReplayed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// Multi-command batch containing DAP_Info must not replay on lost response.
	client, peer := net.Pipe()
	go func() {
		defer peer.Close()
		buf := make([]byte, 64)
		_, _ = peer.Read(buf)
	}()
	attempts := 0
	backend := newManagedBackend(func(context.Context) (net.Conn, error) {
		attempts++
		return nil, errors.New("unexpected redial")
	}, mux.HelloConfig{}, t.Logf)
	backend.client = mux.NewClient(client)
	res, err := backend.SubmitDAPBatch(ctx, [][]byte{{0x00, 0x04}, {0x05, 0x00, 0x01}})
	if err != nil {
		t.Fatalf("SubmitDAPBatch: %v", err)
	}
	if _, err := res[0].Wait(ctx); err == nil || attempts != 0 {
		t.Fatalf("batch slot 0: err=%v redials=%d", err, attempts)
	}
	if _, err := res[1].Wait(ctx); err == nil || attempts != 0 {
		t.Fatalf("batch slot 1: err=%v redials=%d", err, attempts)
	}

	// Single DAP_Info superseded by a later stateful command must not replay either.
	c2, p2 := net.Pipe()
	readDone := make(chan struct{})
	go func() {
		defer p2.Close()
		var h [mux.HeaderSize]byte
		for range 2 {
			if _, err := io.ReadFull(p2, h[:]); err != nil {
				return
			}
			body := make([]byte, binary.LittleEndian.Uint16(h[4:6]))
			if _, err := io.ReadFull(p2, body); err != nil {
				return
			}
		}
		close(readDone)
	}()
	b2 := newManagedBackend(func(context.Context) (net.Conn, error) {
		attempts++
		return nil, errors.New("unexpected redial")
	}, mux.HelloConfig{}, t.Logf)
	b2.client = mux.NewClient(c2)
	r1, err := b2.SubmitDAPBatch(ctx, [][]byte{{0x00, 0x04}})
	if err != nil {
		t.Fatalf("submit 1: %v", err)
	}
	r2, err := b2.SubmitDAPBatch(ctx, [][]byte{{0x05, 0x00, 0x01}})
	if err != nil {
		t.Fatalf("submit 2: %v", err)
	}
	<-readDone
	if _, err := r1[0].Wait(ctx); err == nil || attempts != 0 {
		t.Fatalf("superseded info: err=%v redials=%d", err, attempts)
	}
	if _, err := r2[0].Wait(ctx); err == nil || attempts != 0 {
		t.Fatalf("stateful cmd: err=%v redials=%d", err, attempts)
	}
}

func startMockProbeConn(t *testing.T) (clientSide, serverSide net.Conn) {
	t.Helper()
	c, s := net.Pipe()
	go func() {
		defer s.Close()
		var hdr [mux.HeaderSize]byte
		for {
			if _, err := io.ReadFull(s, hdr[:]); err != nil {
				return
			}
			plen := int(binary.LittleEndian.Uint16(hdr[4:6]))
			body := make([]byte, plen)
			if plen > 0 {
				if _, err := io.ReadFull(s, body); err != nil {
					return
				}
			}
			writeFrame := func(ch, flags uint8, payload []byte) {
				wire := make([]byte, mux.HeaderSize+len(payload))
				wire[0], wire[1], wire[2], wire[3] = mux.Magic0, mux.Magic1, ch, flags
				binary.LittleEndian.PutUint16(wire[4:6], uint16(len(payload)))
				copy(wire[mux.HeaderSize:], payload)
				_, _ = s.Write(wire)
			}
			switch hdr[2] {
			case mux.ChControl:
				if hdr[3] == mux.CtrlHelloReq {
					name := "ESP32S3 CMSIS-DAP"
					resp := make([]byte, 6+len(name))
					resp[0] = mux.ProtocolVersion
					binary.LittleEndian.PutUint16(resp[1:3], 512)
					resp[3] = 8
					resp[4] = mux.CapSWD | mux.CapUART
					resp[5] = uint8(len(name))
					copy(resp[6:], name)
					writeFrame(mux.ChControl, mux.CtrlHelloResp, resp)
				} else if hdr[3] == mux.CtrlPing {
					writeFrame(mux.ChControl, mux.CtrlPong, body)
				}
			case mux.ChDAP:
				writeFrame(mux.ChDAP, hdr[3], []byte{body[0], 0x55})
			}
		}
	}()
	return c, s
}

func TestIdempotentProbeSetupCommandsReplayOnStaleConn(t *testing.T) {
	safeCmds := [][]byte{
		{0x00, 0x04},                         // DAP_Info
		{0x01, 0x00, 0x01},                   // DAP_HostStatus
		{0x02, 0x01},                         // DAP_Connect(SWD)
		{0x03},                               // DAP_Disconnect
		{0x04, 0x00, 0x64, 0x00, 0x00, 0x00}, // DAP_TransferConfigure
		{0x11, 0x40, 0x42, 0x0f, 0x00},       // DAP_SWJ_Clock
		{0x13, 0x00},                         // DAP_SWD_Configure
	}
	for _, cmd := range safeCmds {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		redials := 0
		backend := newManagedBackend(func(context.Context) (net.Conn, error) {
			redials++
			c, _ := startMockProbeConn(t)
			return c, nil
		}, mux.HelloConfig{PacketSize: 512, PacketCount: 8}, t.Logf)
		backend.client = mockLostResponse(t, cmd)

		resp, err := backend.ExecDAP(ctx, cmd)
		cancel()
		backend.Disconnect()
		if err != nil || redials != 1 || len(resp) != 2 || resp[0] != cmd[0] || resp[1] != 0x55 {
			t.Fatalf("cmd %x failed safe replay: resp=%x err=%v redials=%d", cmd, resp, err, redials)
		}
	}
}

func TestMaintainLoopAutoReconnectsInBackground(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	peers := make(chan net.Conn, 4)
	backend := newManagedBackend(func(context.Context) (net.Conn, error) {
		c, s := startMockProbeConn(t)
		peers <- s
		return c, nil
	}, mux.HelloConfig{PacketSize: 512, PacketCount: 8}, t.Logf)
	defer backend.Disconnect()

	backend.StartSession(ctx)

	var firstPeer net.Conn
	select {
	case firstPeer = <-peers:
	case <-ctx.Done():
		t.Fatalf("initial background connect did not happen")
	}

	// Simulate abrupt wireless drop while debugger is idle; maintainLoop must reconnect automatically.
	_ = firstPeer.Close()

	var secondPeer net.Conn
	select {
	case secondPeer = <-peers:
	case <-ctx.Done():
		t.Fatalf("background auto-reconnect did not trigger after connection loss")
	}
	defer secondPeer.Close()

	// Wait briefly for Hello() completion, then verify ExecDAP succeeds without another dial.
	deadline := time.Now().Add(time.Second)
	for backend.NegotiatedPacketCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	resp, err := backend.ExecDAP(ctx, []byte{0x02, 0x01})
	if err != nil || len(resp) != 2 || resp[0] != 0x02 {
		t.Fatalf("ExecDAP after background reconnect failed: resp=%x err=%v", resp, err)
	}
}
