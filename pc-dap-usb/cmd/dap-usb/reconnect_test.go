package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/mux"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/transport"
)

func TestProbeIdentityIsPinnedAcrossDHCP(t *testing.T) {
	a := transport.DiscoveredProbe{ID: "112233445566", IP: "192.0.2.1"}
	b := transport.DiscoveredProbe{ID: "112233445577", IP: a.IP}
	var d discoveryTarget
	if _, err := d.selectProbe([]transport.DiscoveredProbe{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.selectProbe([]transport.DiscoveredProbe{b, {IP: a.IP}}); err == nil {
		t.Fatal("accepted wrong board or legacy response")
	}
	a.IP = "192.0.2.2"
	if got, err := d.selectProbe([]transport.DiscoveredProbe{b, a}); err != nil || got != a {
		t.Fatalf("probe after DHCP: %+v %v", got, err)
	}

	m := newManagedBackend(func(context.Context) (net.Conn, error) {
		c, p := net.Pipe()
		go func() {
			defer p.Close()
			if _, err := io.CopyN(io.Discard, p, 28); err != nil {
				return
			}
			p.Write(append([]byte{mux.Magic0, mux.Magic1, 0, mux.CtrlHelloResp, 18, 0, 1, 0, 2, 8, 1, 0}, []byte(b.ID)...))
			io.Copy(io.Discard, p)
		}()
		return c, nil
	}, mux.HelloConfig{}, t.Logf)
	defer m.Disconnect()
	m.discovery = &d
	if err := m.Connect(t.Context()); err == nil || m.client != nil {
		t.Fatal("published mismatched HELLO")
	}
}

func TestRejectUnsupportedUARTCodingBeforeCaching(t *testing.T) {
	m := newManagedBackend(nil, mux.HelloConfig{EnableUART: true}, t.Logf)
	defer m.Disconnect()
	for _, valid := range []lineCoding{{300, 1, 0, 5}, {4000000, 2, 2, 8}, {9600, 0, 0, 8}} {
		if err := m.SetUARTLineCoding(valid.baud, valid.stop, valid.parity, valid.bits); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []lineCoding{
		{299, 0, 0, 8}, {4000001, 0, 0, 8}, {9600, 1, 0, 8}, {9600, 2, 0, 5},
		{9600, 3, 0, 8}, {9600, 0, 3, 8}, {9600, 0, 0, 4}, {9600, 0, 0, 9},
	} {
		if err := m.SetUARTLineCoding(bad.baud, bad.stop, bad.parity, bad.bits); err == nil {
			t.Errorf("accepted unsupported coding %+v", bad)
		}
	}
	if *m.coding != (lineCoding{9600, 0, 0, 8}) {
		t.Fatal("invalid request replaced the last valid coding")
	}
}

func TestSerialCodingBeforeHelloAndReconnect(t *testing.T) {
	var ids [][16]byte
	reports := make(chan []byte, 2)
	m := newManagedBackend(func(context.Context) (net.Conn, error) {
		c, p := net.Pipe()
		go func() {
			defer p.Close()
			var req [28]byte
			if _, err := io.ReadFull(p, req[:]); err != nil {
				return
			}
			p.Write([]byte{mux.Magic0, mux.Magic1, 0, mux.CtrlHelloResp, 6, 0, 1, 0, 2, 8, 3, 0})
			var lc [13]byte
			if _, err := io.ReadFull(p, lc[:]); err != nil {
				return
			}
			reports <- append(req[12:], lc[:]...)
			io.Copy(io.Discard, p)
		}()
		return c, nil
	}, mux.HelloConfig{EnableUART: true}, t.Logf)
	defer m.Disconnect()
	if err := m.SetUARTLineCoding(9600, 2, 1, 7); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := m.Connect(t.Context()); err != nil {
			t.Fatal(err)
		}
		select {
		case msg := <-reports:
			ids = append(ids, [16]byte(msg[:16]))
			if msg[18] != mux.ChUARTCtrl || binary.LittleEndian.Uint32(msg[22:26]) != 9600 || !bytes.Equal(msg[26:], []byte{2, 1, 7}) {
				t.Fatalf("bad coding: %x", msg[16:])
			}
		case <-time.After(time.Second):
			t.Fatal("missing line coding")
		}
		m.dropClient(m.client)
	}
	if ids[0] == [16]byte{} || ids[1] != ids[0] {
		t.Fatal("client identity changed")
	}
}

func TestOfflineEnumerationDoesNotWaitForHello(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	m := newManagedBackend(func(context.Context) (net.Conn, error) { return a, nil }, mux.HelloConfig{}, t.Logf)
	defer m.Disconnect()
	ended := make(chan error, 1)
	go func() { ended <- m.Connect(t.Context()) }()
	b.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.CopyN(io.Discard, b, 28); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	go func() { m.NegotiatedPacketCount(); m.Disconnect(); close(ready) }()
	select {
	case <-ready:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("enumeration blocked behind HELLO")
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("stale connection published")
		}
	case <-time.After(time.Second):
		t.Fatal("disconnect did not cancel hello")
	}
}

func TestAutoAttachPort(t *testing.T) {
	if validateAttach("127.0.0.1:4240", true) == nil || validateAttach("127.0.0.1:4240", false) != nil || validateAttach("127.0.0.1:3240", true) != nil {
		t.Fatal("USB/IP port handling")
	}
}
