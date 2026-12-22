package mux

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func serveMockESP32(t *testing.T, serverConn net.Conn) {
	t.Helper()
	defer serverConn.Close()
	hdr := make([]byte, HeaderSize)
	for {
		if _, err := io.ReadFull(serverConn, hdr); err != nil {
			return
		}
		if hdr[0] != Magic0 || hdr[1] != Magic1 {
			t.Errorf("bad magic: %x", hdr[:2])
			return
		}
		ch := hdr[2]
		flags := hdr[3]
		plen := int(binary.LittleEndian.Uint16(hdr[4:6]))
		payload := make([]byte, plen)
		if plen > 0 {
			if _, err := io.ReadFull(serverConn, payload); err != nil {
				return
			}
		}

		writeResp := func(rc, rf uint8, body []byte) {
			frame := make([]byte, HeaderSize+len(body))
			frame[0], frame[1], frame[2], frame[3] = Magic0, Magic1, rc, rf
			binary.LittleEndian.PutUint16(frame[4:6], uint16(len(body)))
			copy(frame[HeaderSize:], body)
			// Write in fragmented chunks to test client reassembly.
			_, _ = serverConn.Write(frame[:3])
			_, _ = serverConn.Write(frame[3:])
		}

		switch ch {
		case ChControl:
			if flags == CtrlHelloReq {
				name := "ESP32S3 CMSIS-DAP"
				resp := make([]byte, 6+len(name))
				resp[0] = ProtocolVersion
				binary.LittleEndian.PutUint16(resp[1:3], 512)
				resp[3] = 4
				resp[4] = CapSWD | CapUART
				resp[5] = uint8(len(name))
				copy(resp[6:], name)
				writeResp(ChControl, CtrlHelloResp, resp)
			} else if flags == CtrlPing {
				writeResp(ChControl, CtrlPong, payload)
			}
		case ChDAP:
			// Echo DAP_Info(0x00, 0x04) -> "2.1.1"
			if len(payload) >= 2 && payload[0] == 0x00 && payload[1] == 0x04 {
				ver := "2.1.1"
				resp := append([]byte{0x00, uint8(len(ver))}, []byte(ver)...)
				writeResp(ChDAP, flags, resp)
			} else {
				writeResp(ChDAP, flags, append([]byte{payload[0], 0x00}, payload[1:]...))
			}
		case ChUARTData:
			// Loop UART back to PC.
			writeResp(ChUARTData, 0, payload)
		}
	}
}

func TestMuxHelloPingDAPAndUART(t *testing.T) {
	cConn, sConn := net.Pipe()
	go serveMockESP32(t, sConn)

	client := NewClient(cConn)
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	caps, err := client.Hello(ctx, HelloConfig{
		PacketSize:  512,
		PacketCount: 4,
		EnableUART:  true,
	})
	if err != nil {
		t.Fatalf("Hello failed: %v", err)
	}
	if caps.PacketSize != 512 || caps.PacketCount != 4 || caps.BoardName != "ESP32S3 CMSIS-DAP" {
		t.Fatalf("unexpected caps: %+v", caps)
	}

	rtt, err := client.Ping(ctx)
	if err != nil || rtt < 0 {
		t.Fatalf("Ping failed: rtt=%v err=%v", rtt, err)
	}

	resp, err := client.ExecDAP(ctx, []byte{0x00, 0x04})
	if err != nil {
		t.Fatalf("ExecDAP failed: %v", err)
	}
	if string(resp[2:]) != "2.1.1" {
		t.Fatalf("unexpected DAP_Info response: %x", resp)
	}

	if err := client.WriteUART([]byte("hello uart")); err != nil {
		t.Fatalf("WriteUART failed: %v", err)
	}
	select {
	case got := <-client.UARTReceiveChannel():
		if string(got) != "hello uart" {
			t.Fatalf("unexpected UART loopback: %q", string(got))
		}
	case <-ctx.Done():
		t.Fatalf("timed out waiting for UART loopback")
	}
}

type countingConn struct {
	net.Conn
	writes atomic.Int32
}

func (c *countingConn) Write(p []byte) (int, error) {
	c.writes.Add(1)
	return c.Conn.Write(p)
}

func TestMuxStartDAPBatchCoalescedWriteAndOutOfOrderReplies(t *testing.T) {
	cConn, sConn := net.Pipe()
	cc := &countingConn{Conn: cConn}
	client := NewClient(cc)
	defer client.Close()

	go func() {
		defer sConn.Close()
		type reqFrame struct {
			seq  uint8
			body []byte
		}
		var frames []reqFrame
		var hdr [HeaderSize]byte
		for range 3 {
			if _, err := io.ReadFull(sConn, hdr[:]); err != nil {
				t.Errorf("read hdr: %v", err)
				return
			}
			body := make([]byte, binary.LittleEndian.Uint16(hdr[4:6]))
			if _, err := io.ReadFull(sConn, body); err != nil {
				t.Errorf("read body: %v", err)
				return
			}
			frames = append(frames, reqFrame{seq: hdr[3], body: body})
		}
		// Reply in reverse order to verify seq demultiplexing.
		for i := len(frames) - 1; i >= 0; i-- {
			resp := append([]byte{0xAA}, frames[i].body...)
			wire := make([]byte, HeaderSize+len(resp))
			wire[0], wire[1], wire[2], wire[3] = Magic0, Magic1, ChDAP, frames[i].seq
			binary.LittleEndian.PutUint16(wire[4:6], uint16(len(resp)))
			copy(wire[HeaderSize:], resp)
			_, _ = sConn.Write(wire)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	cmds := [][]byte{{0x05, 1}, {0x05, 2}, {0x05, 3}}
	pendings, err := client.StartDAPBatch(ctx, cmds)
	if err != nil {
		t.Fatalf("StartDAPBatch failed: %v", err)
	}
	if got := cc.writes.Load(); got != 1 {
		t.Fatalf("expected 1 coalesced Write, got %d", got)
	}
	for i, p := range pendings {
		resp, err := p.Wait(ctx)
		if err != nil {
			t.Fatalf("wait %d: %v", i, err)
		}
		if len(resp) != 3 || resp[0] != 0xAA || resp[2] != byte(i+1) {
			t.Fatalf("slot %d unexpected resp: %x", i, resp)
		}
	}
}

func TestMuxKeepalivePingAndDeadStreamTimeout(t *testing.T) {
	// 1. Healthy peer answering CtrlPing must keep idle stream alive beyond timeout.
	c1, s1 := net.Pipe()
	go serveMockESP32(t, s1)
	aliveClient := NewClient(c1)
	defer aliveClient.Close()
	aliveClient.SetKeepalive(35*time.Millisecond, 130*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := aliveClient.Hello(ctx, HelloConfig{PacketSize: 512, PacketCount: 8}); err != nil {
		t.Fatalf("Hello aliveClient: %v", err)
	}
	time.Sleep(190 * time.Millisecond)
	select {
	case <-aliveClient.Closed():
		t.Fatalf("healthy idle mux client unexpectedly timed out")
	default:
	}
	if resp, err := aliveClient.ExecDAP(ctx, []byte{0x00, 0x04}); err != nil || string(resp[2:]) != "2.1.1" {
		t.Fatalf("ExecDAP after idle keepalive failed: resp=%x err=%v", resp, err)
	}

	// 2. Peer that stops answering after Hello (dead NAT/wireless hole) must close promptly.
	c2, s2 := net.Pipe()
	go func() {
		defer s2.Close()
		var hdr [HeaderSize]byte
		if _, err := io.ReadFull(s2, hdr[:]); err != nil {
			return
		}
		plen := int(binary.LittleEndian.Uint16(hdr[4:6]))
		if plen > 0 {
			_, _ = io.CopyN(io.Discard, s2, int64(plen))
		}
		if hdr[2] == ChControl && hdr[3] == CtrlHelloReq {
			name := "ESP32S3"
			body := make([]byte, 6+len(name))
			body[0] = ProtocolVersion
			binary.LittleEndian.PutUint16(body[1:3], 512)
			body[3] = 8
			body[4] = CapSWD
			body[5] = uint8(len(name))
			copy(body[6:], name)
			wire := make([]byte, HeaderSize+len(body))
			wire[0], wire[1], wire[2], wire[3] = Magic0, Magic1, ChControl, CtrlHelloResp
			binary.LittleEndian.PutUint16(wire[4:6], uint16(len(body)))
			copy(wire[HeaderSize:], body)
			_, _ = s2.Write(wire)
		}
		// Drain outgoing CtrlPing bytes silently without replying.
		_, _ = io.Copy(io.Discard, s2)
	}()

	deadClient := NewClient(c2)
	defer deadClient.Close()
	deadClient.SetKeepalive(30*time.Millisecond, 110*time.Millisecond)
	if _, err := deadClient.Hello(ctx, HelloConfig{PacketSize: 512, PacketCount: 8}); err != nil {
		t.Fatalf("Hello deadClient: %v", err)
	}
	select {
	case <-deadClient.Closed():
	case <-time.After(700 * time.Millisecond):
		t.Fatalf("dead mux stream was not closed by keepalive timeout")
	}
}
