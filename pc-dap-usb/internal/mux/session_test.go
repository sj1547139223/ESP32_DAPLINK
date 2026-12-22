package mux

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestKeepaliveTimeoutOnTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	peer, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	go func() {
		if _, err := io.CopyN(io.Discard, peer, 12); err != nil {
			return
		}
		peer.Write([]byte{Magic0, Magic1, ChControl, CtrlHelloResp, 6, 0, 1, 0, 2, 8, 1, 0})
		io.Copy(io.Discard, peer)
	}()
	c := NewClient(conn)
	defer c.Close()
	c.SetKeepalive(20*time.Millisecond, 80*time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c.Hello(ctx, HelloConfig{PacketSize: 512, PacketCount: 8}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-c.Closed():
	case <-ctx.Done():
		t.Fatal("keepalive timeout did not close TCP")
	}
}

func TestBlockedWriteClosesStream(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewClient(a)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := c.StartDAP(ctx, []byte{5}); err == nil {
		t.Fatal("unexpected write to stalled peer")
	}
	select {
	case <-c.Closed():
	case <-time.After(time.Second):
		t.Fatal("hung writer")
	}
}

func TestExtendedHelloAndPeerPing(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := NewClient(a)
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	b.SetDeadline(time.Now().Add(2 * time.Second))
	id := [16]byte{1, 2, 3}
	got := make(chan NegotiatedCaps, 1)
	go func() {
		caps, _ := c.Hello(ctx, HelloConfig{ClientID: id, PacketSize: 512, PacketCount: 8})
		got <- caps
	}()
	var frame [28]byte
	if _, err := io.ReadFull(b, frame[:]); err != nil || binary.LittleEndian.Uint16(frame[4:]) != 22 || [16]byte(frame[12:]) != id {
		t.Fatalf("hello %x: %v", frame, err)
	}
	b.Write(append([]byte{Magic0, Magic1, 0, CtrlHelloResp, 19, 0, 1, 0, 2, 8, 1, 1, 'A'}, []byte("abcdef012345")...))
	if caps := <-got; caps.ProbeID != "abcdef012345" || caps.BoardName != "A" {
		t.Fatalf("caps %+v", caps)
	}
	b.Write([]byte{Magic0, Magic1, 0, CtrlPing, 8, 0, 1, 2, 3, 4, 5, 6, 7, 8})
	var reply [14]byte
	if _, err := io.ReadFull(b, reply[:]); err != nil || reply != [14]byte{Magic0, Magic1, 0, CtrlPong, 8, 0, 1, 2, 3, 4, 5, 6, 7, 8} {
		t.Fatalf("pong %x: %v", reply, err)
	}
}
