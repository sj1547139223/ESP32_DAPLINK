package usbip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func importTestDevice(t *testing.T, s *Server) net.Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.Serve(t.Context(), ln) }()
	c := dialAndImport(t, ln.Addr().String())
	t.Cleanup(func() { _ = c.Close() })
	if err := c.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return c
}

func expectSubmit(t *testing.T, c net.Conn, seq uint32, status int32, actual uint32, in bool) []byte {
	t.Helper()
	cmd, got, st, n, data := readRet(t, c, in)
	if cmd != RetSubmit || got != seq || st != status || n != actual {
		t.Fatalf("cmd=%d seq=%d status=%d length=%d, want RET_SUBMIT seq=%d status=%d length=%d", cmd, got, st, n, seq, status, actual)
	}
	return data
}

func TestCDCShortReadsFIFOAndImmediateUnlink(t *testing.T) {
	b := newFakeBackend()
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, true, ""), b, nil))
	sendSubmit(t, c, 1, DirIn, 2, 16, [8]byte{}, nil)
	expectUnlink(t, c, 2, 1, StatusECONNRESET)
	for i, n := range []uint32{4, 1, 4, 2, 8, 64, 64, 64, 64} {
		sendSubmit(t, c, 10+uint32(i), DirIn, 3, n, [8]byte{}, nil)
	}
	expectUnlink(t, c, 3, 11, StatusECONNRESET)
	expectUnlink(t, c, 4, 11, StatusOK)
	b.uartCh <- []byte("ABCDEFGH")
	b.uartCh <- []byte("IJKL")
	frame := make([]byte, 256)
	for i := range frame {
		frame[i] = byte(i)
	}
	b.uartCh <- frame
	chunks := [][]byte{[]byte("ABCD"), []byte("EFGH"), []byte("IJ"), []byte("KL"), frame[:64], frame[64:128], frame[128:192], frame[192:]}
	for i, seq := range []uint32{10, 12, 13, 14, 15, 16, 17, 18} {
		want := chunks[i]
		if got := expectSubmit(t, c, seq, StatusOK, uint32(len(want)), true); !bytes.Equal(got, want) {
			t.Fatalf("seq=%d: got %x, want %x", seq, got, want)
		}
	}
	expectUnlink(t, c, 19, 18, StatusOK)
}

func TestCDCUnlinkRacingDataPreservesBytes(t *testing.T) {
	b := newFakeBackend()
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, true, ""), b, nil))
	for i := uint32(1); i <= 64; i++ {
		seq := 3 * i
		sendSubmit(t, c, seq, DirIn, 3, 1, [8]byte{}, nil)
		b.uartCh <- []byte{byte(i)}
		sendUnlink(t, c, seq+1, seq)
		cmd, got, status, _, data := readRet(t, c, true)
		switch {
		case cmd == RetUnlink && got == seq+1 && status == StatusECONNRESET:
			sendSubmit(t, c, seq+2, DirIn, 3, 1, [8]byte{}, nil)
			data = expectSubmit(t, c, seq+2, StatusOK, 1, true)
		case cmd == RetSubmit && got == seq && status == StatusOK:
			if cmd, got, status, _, _ := readRet(t, c, false); cmd != RetUnlink || got != seq+1 || status != StatusOK {
				t.Fatalf("late unlink got cmd=%d seq=%d status=%d", cmd, got, status)
			}
		default:
			t.Fatalf("race got cmd=%d seq=%d status=%d", cmd, got, status)
		}
		if !bytes.Equal(data, []byte{byte(i)}) {
			t.Fatalf("iteration %d got %x", i, data)
		}
	}
}

type trackedBackend struct {
	*fakeBackend
	disconnects atomic.Int32
}

func (b *trackedBackend) Disconnect() { b.disconnects.Add(1) }

func TestExclusiveImportAndReattach(t *testing.T) {
	b := &trackedBackend{fakeBackend: newFakeBackend()}
	s := NewServer(BuildDeviceProfile(ModeWinUSB, true, ""), b, nil)
	c := importTestDevice(t, s)
	addr := c.RemoteAddr().String()
	other, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	_ = other.SetDeadline(time.Now().Add(time.Second))
	var req [40]byte
	binary.BigEndian.PutUint16(req[:2], Version)
	binary.BigEndian.PutUint16(req[2:4], OpReqImport)
	copy(req[8:], "1-1")
	if _, err := other.Write(req[:]); err != nil {
		t.Fatal(err)
	}
	var reply [8]byte
	if _, err := io.ReadFull(other, reply[:]); err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint16(reply[2:4]) != OpRepImport || binary.BigEndian.Uint32(reply[4:]) == 0 {
		t.Fatalf("unexpected duplicate import reply %x", reply)
	}
	sendSubmit(t, c, 1, DirOut, 3, 2, [8]byte{}, []byte("ok"))
	expectSubmit(t, c, 1, StatusOK, 2, false)
	if s.AttachedCount() != 1 || b.disconnects.Load() != 0 {
		t.Fatal("failed import disturbed the original session")
	}
	_ = c.Close()
	deadline := time.Now().Add(time.Second)
	for s.AttachedCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	next := dialAndImport(t, addr)
	defer next.Close()
	if s.AttachedCount() != 1 || b.disconnects.Load() != 1 {
		t.Fatal("device not released for reimport")
	}
}

type codingBackend struct{ *fakeBackend }

func (b *codingBackend) SetUARTLineCoding(baud uint32, stop, parity, bits uint8) error {
	if baud == 9600 {
		return errors.New("rejected")
	}
	return b.fakeBackend.SetUARTLineCoding(baud, stop, parity, bits)
}

func TestCDCLineCodingFailurePreservesLastSuccess(t *testing.T) {
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, true, ""), &codingBackend{newFakeBackend()}, nil))
	setup := [8]byte{0x21, 0x20, 0, 0, 1, 0, 7}
	good := []byte{0x00, 0xe1, 0, 0, 2, 1, 7}
	sendSubmit(t, c, 1, DirOut, 0, 7, setup, good)
	expectSubmit(t, c, 1, StatusOK, 7, false)
	sendSubmit(t, c, 2, DirOut, 0, 7, setup, []byte{0x80, 0x25, 0, 0, 0, 0, 8})
	expectSubmit(t, c, 2, StatusEPIPE, 0, false)
	sendSubmit(t, c, 3, DirOut, 0, 6, setup, good[:6])
	expectSubmit(t, c, 3, StatusEPIPE, 0, false)
	sendSubmit(t, c, 4, DirIn, 0, 7, [8]byte{0xa1, 0x21, 0, 0, 1, 0, 7}, nil)
	if got := expectSubmit(t, c, 4, StatusOK, 7, true); !bytes.Equal(got, good) {
		t.Fatalf("GET_LINE_CODING returned %x, want %x", got, good)
	}
}

func TestDisabledCDCStallsEndpointsAndClassRequests(t *testing.T) {
	b := newFakeBackend()
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, false, ""), b, nil))
	sendSubmit(t, c, 1, DirIn, 2, 16, [8]byte{}, nil)
	sendSubmit(t, c, 2, DirIn, 3, 64, [8]byte{}, nil)
	sendSubmit(t, c, 3, DirOut, 3, 1, [8]byte{}, []byte{1})
	sendSubmit(t, c, 4, DirOut, 0, 7, [8]byte{0x21, 0x20, 0, 0, 1, 0, 7}, []byte{0x80, 0x25, 0, 0, 0, 0, 8})
	sendSubmit(t, c, 5, DirIn, 0, 7, [8]byte{0xa1, 0x21, 0, 0, 1, 0, 7}, nil)
	sendSubmit(t, c, 6, DirOut, 0, 0, [8]byte{0x21, 0x22, 0, 0, 1}, nil)
	for seq := uint32(1); seq <= 6; seq++ {
		expectSubmit(t, c, seq, StatusEPIPE, 0, false)
	}
	if b.lastBaud.Load() != 0 || len(b.uartCh) != 0 {
		t.Fatal("disabled CDC reached backend")
	}
}

func TestHIDSetReportOutputUsesDAPQueue(t *testing.T) {
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeHID, false, ""), newFakeBackend(), nil))
	sendSubmit(t, c, 1, DirOut, 0, 1, [8]byte{0x21, 9, 0, 3, 0, 0, 1}, []byte{1})
	expectSubmit(t, c, 1, StatusOK, 1, false)
	sendSubmit(t, c, 2, DirOut, 0, 1, [8]byte{0x21, 9, 0, 1, 0, 0, 1}, []byte{1})
	expectSubmit(t, c, 2, StatusEPIPE, 0, false)
	report := make([]byte, 64)
	report[1] = 4
	sendSubmit(t, c, 3, DirOut, 0, 64, [8]byte{0x21, 9, 0, 2, 0, 0, 64}, report)
	expectSubmit(t, c, 3, StatusOK, 64, false)
	sendSubmit(t, c, 4, DirIn, 1, 64, [8]byte{}, nil)
	want := make([]byte, 64)
	copy(want, "\x00\x052.1.1")
	if got := expectSubmit(t, c, 4, StatusOK, 64, true); !bytes.Equal(got, want) {
		t.Fatalf("bad HID response %x", got)
	}
}

type abortBackend struct {
	*fakeBackend
	submitted chan byte
	responses chan []byte
}

func (b *abortBackend) NegotiatedPacketCount() uint8 { return 1 }

func (b *abortBackend) SubmitDAPBatch(_ context.Context, cmds [][]byte) ([]PendingDAPResult, error) {
	if len(cmds) != 1 || cmds[0][0] == 7 {
		return nil, errors.New("unexpected batch")
	}
	b.submitted <- cmds[0][0]
	return []PendingDAPResult{b}, nil
}

func (b *abortBackend) Wait(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case resp := <-b.responses:
		return resp, nil
	}
}

func (b *abortBackend) AbortDAP(context.Context) error {
	b.submitted <- 7
	return nil
}

func TestAbortBypassesFullWindowWithoutConsumingIN(t *testing.T) {
	b := &abortBackend{newFakeBackend(), make(chan byte, 4), make(chan []byte, 2)}
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, false, ""), b, nil))
	sendSubmit(t, c, 11, DirIn, 1, 512, [8]byte{}, nil)
	sendSubmit(t, c, 12, DirIn, 1, 512, [8]byte{}, nil)
	sendSubmit(t, c, 1, DirOut, 1, 2, [8]byte{}, []byte{5, 1})
	sendSubmit(t, c, 2, DirOut, 1, 2, [8]byte{}, []byte{6, 2})
	sendSubmit(t, c, 3, DirOut, 1, 1, [8]byte{}, []byte{7})
	expectSubmit(t, c, 1, StatusOK, 2, false)
	expectSubmit(t, c, 3, StatusOK, 1, false)
	for _, want := range []byte{5, 7} {
		select {
		case got := <-b.submitted:
			if got != want {
				t.Fatalf("backend saw %x, want %x", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("missing command %x", want)
		}
	}
	expectUnlink(t, c, 4, 3, StatusOK)
	b.responses <- []byte{5, 1}
	if got := expectSubmit(t, c, 11, StatusOK, 2, true); !bytes.Equal(got, []byte{5, 1}) {
		t.Fatalf("first IN received %x", got)
	}
	expectSubmit(t, c, 2, StatusOK, 2, false)
	b.responses <- []byte{6, 2}
	if got := expectSubmit(t, c, 12, StatusOK, 2, true); !bytes.Equal(got, []byte{6, 2}) {
		t.Fatalf("second IN received %x", got)
	}
}

type blockingAbortBackend struct {
	*fakeBackend
	started chan struct{}
}

func (b *blockingAbortBackend) AbortDAP(ctx context.Context) error {
	close(b.started)
	<-ctx.Done()
	return ctx.Err()
}

func TestUnlinkInFlightHIDAbort(t *testing.T) {
	b := &blockingAbortBackend{newFakeBackend(), make(chan struct{})}
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeHID, false, ""), b, nil))
	report := make([]byte, 64)
	report[0] = 7
	sendSubmit(t, c, 1, DirOut, 0, 64, [8]byte{0x21, 9, 0, 2, 0, 0, 64}, report)
	select {
	case <-b.started:
	case <-time.After(time.Second):
		t.Fatal("abort did not start")
	}
	expectUnlink(t, c, 2, 1, StatusECONNRESET)
	sendSubmit(t, c, 3, DirOut, 1, 2, [8]byte{}, []byte{0, 4})
	expectSubmit(t, c, 3, StatusOK, 2, false)
	sendSubmit(t, c, 4, DirIn, 1, 64, [8]byte{}, nil)
	if got := expectSubmit(t, c, 4, StatusOK, 64, true); string(got[2:7]) != "2.1.1" {
		t.Fatalf("unexpected response after abort cancellation %x", got)
	}
}

type negotiatingBackend struct {
	*offlineMaintainerBackend
	ready chan struct{}
}

func (b *negotiatingBackend) NegotiatedPacketCount() uint8 {
	<-b.ready
	return 1
}

func TestOfflineEnumerationDoesNotWaitForPacketCount(t *testing.T) {
	b := &negotiatingBackend{
		offlineMaintainerBackend: &offlineMaintainerBackend{startedCh: make(chan struct{}), stoppedCh: make(chan struct{})},
		ready:                    make(chan struct{}),
	}
	defer close(b.ready)
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, true, ""), b, nil))
	sendSubmit(t, c, 1, DirIn, 0, 18, [8]byte{0x80, 6, 0, 1, 0, 0, 18}, nil)
	expectSubmit(t, c, 1, StatusOK, 18, true)
}
