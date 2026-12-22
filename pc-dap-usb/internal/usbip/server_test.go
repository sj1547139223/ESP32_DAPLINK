package usbip

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeBackend struct {
	uartCh       chan []byte
	lastBaud     atomic.Uint32
	connectCount int
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{uartCh: make(chan []byte, 8)}
}

func (f *fakeBackend) Connect(ctx context.Context) error {
	f.connectCount++
	return nil
}

func (f *fakeBackend) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	if len(cmd) >= 2 && cmd[0] == 0x00 && cmd[1] == 0x04 {
		return []byte{0x00, 0x05, '2', '.', '1', '.', '1'}, nil
	}
	return append([]byte{cmd[0], 0x00}, cmd[1:]...), nil
}

func (f *fakeBackend) WriteUART(data []byte) error {
	cp := append([]byte(nil), data...)
	f.uartCh <- cp
	return nil
}

func (f *fakeBackend) SetUARTLineCoding(baud uint32, stopBits, parity, dataBits uint8) error {
	f.lastBaud.Store(baud)
	return nil
}

func (f *fakeBackend) UARTReceiveChannel() <-chan []byte {
	return f.uartCh
}

func (f *fakeBackend) Disconnect() {}

func sendSubmit(t *testing.T, w io.Writer, seq, dir, ep, length uint32, setup [8]byte, outData []byte) {
	t.Helper()
	var hdr [48]byte
	binary.BigEndian.PutUint32(hdr[0:4], CmdSubmit)
	binary.BigEndian.PutUint32(hdr[4:8], seq)
	binary.BigEndian.PutUint32(hdr[8:12], 0x00010001)
	binary.BigEndian.PutUint32(hdr[12:16], dir)
	binary.BigEndian.PutUint32(hdr[16:20], ep)
	binary.BigEndian.PutUint32(hdr[24:28], length)
	copy(hdr[40:48], setup[:])
	if _, err := w.Write(hdr[:]); err != nil {
		t.Fatalf("write submit hdr: %v", err)
	}
	if len(outData) > 0 {
		if _, err := w.Write(outData); err != nil {
			t.Fatalf("write submit data: %v", err)
		}
	}
}

func readRet(t *testing.T, r io.Reader, expectIn bool) (cmd, seq uint32, status int32, actual uint32, payload []byte) {
	t.Helper()
	var hdr [48]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read ret hdr: %v", err)
	}
	cmd = binary.BigEndian.Uint32(hdr[0:4])
	seq = binary.BigEndian.Uint32(hdr[4:8])
	status = int32(binary.BigEndian.Uint32(hdr[20:24]))
	actual = binary.BigEndian.Uint32(hdr[24:28])
	if expectIn && cmd == RetSubmit && actual > 0 {
		payload = make([]byte, actual)
		if _, err := io.ReadFull(r, payload); err != nil {
			t.Fatalf("read ret payload: %v", err)
		}
	}
	return
}

func sendUnlink(t *testing.T, w io.Writer, seq, target uint32) {
	t.Helper()
	var hdr [48]byte
	binary.BigEndian.PutUint32(hdr[:4], CmdUnlink)
	binary.BigEndian.PutUint32(hdr[4:8], seq)
	binary.BigEndian.PutUint32(hdr[20:24], target)
	if _, err := w.Write(hdr[:]); err != nil {
		t.Fatal(err)
	}
}

func expectUnlink(t *testing.T, c net.Conn, seq, target uint32, want int32) {
	t.Helper()
	sendUnlink(t, c, seq, target)
	cmd, got, status, _, _ := readRet(t, c, false)
	if cmd != RetUnlink || got != seq || status != want {
		t.Fatalf("unlink %d: cmd=%d seq=%d status=%d, want seq=%d status=%d", target, cmd, got, status, seq, want)
	}
}

func TestWinUSBCompositeAndCDCAndUnlink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend := newFakeBackend()
	profile := BuildDeviceProfile(ModeWinUSB, true, "TEST-0001")
	srv := NewServer(profile, backend, nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	// 1. OP_REQ_DEVLIST
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial devlist: %v", err)
	}
	var reqDev [8]byte
	binary.BigEndian.PutUint16(reqDev[0:2], Version)
	binary.BigEndian.PutUint16(reqDev[2:4], OpReqDevlist)
	_, _ = c1.Write(reqDev[:])

	var repHdr [12]byte
	if _, err := io.ReadFull(c1, repHdr[:]); err != nil {
		t.Fatalf("read devlist hdr: %v", err)
	}
	if binary.BigEndian.Uint16(repHdr[2:4]) != OpRepDevlist || binary.BigEndian.Uint32(repHdr[8:12]) != 1 {
		t.Fatalf("unexpected devlist header: %x", repHdr)
	}
	devBuf := make([]byte, 312+3*4) // 3 interfaces: Vendor + CDC Comm + CDC Data
	if _, err := io.ReadFull(c1, devBuf); err != nil {
		t.Fatalf("read devlist body: %v", err)
	}
	if devBuf[311] != 3 {
		t.Fatalf("expected 3 interfaces, got %d", devBuf[311])
	}
	c1.Close()

	// 2. OP_REQ_IMPORT
	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial import: %v", err)
	}
	defer c2.Close()

	var reqImp [40]byte
	binary.BigEndian.PutUint16(reqImp[0:2], Version)
	binary.BigEndian.PutUint16(reqImp[2:4], OpReqImport)
	copy(reqImp[8:], []byte("1-1"))
	_, _ = c2.Write(reqImp[:])

	impRep := make([]byte, 8+312)
	if _, err := io.ReadFull(c2, impRep); err != nil {
		t.Fatalf("read import reply: %v", err)
	}
	if binary.BigEndian.Uint32(impRep[4:8]) != 0 {
		t.Fatalf("import failed status=%d", binary.BigEndian.Uint32(impRep[4:8]))
	}

	// 3. GET_DESCRIPTOR(BOS)
	sendSubmit(t, c2, 1, DirIn, 0, 255, [8]byte{0x80, 0x06, 0x00, 0x0F, 0x00, 0x00, 0xFF, 0x00}, nil)
	_, seq, status, _, bos := readRet(t, c2, true)
	if seq != 1 || status != StatusOK || len(bos) != 33 || bos[1] != 0x0F {
		t.Fatalf("bad BOS reply: seq=%d status=%d len=%d", seq, status, len(bos))
	}

	// 4. MS OS 2.0 Vendor Request (bRequest=0x01, wIndex=7)
	sendSubmit(t, c2, 2, DirIn, 0, 512, [8]byte{0xC0, VendorReqMSOS20, 0x00, 0x00, 0x07, 0x00, 0x00, 0x02}, nil)
	_, seq, status, _, msos := readRet(t, c2, true)
	if seq != 2 || status != StatusOK || !bytes.Contains(msos, []byte("WINUSB")) {
		t.Fatalf("bad MS OS 2.0 reply: seq=%d status=%d len=%d", seq, status, len(msos))
	}

	// 5. CMSIS-DAP Bulk OUT + IN roundtrip
	sendSubmit(t, c2, 3, DirOut, 1, 2, [8]byte{}, []byte{0x00, 0x04})
	_, seq, status, actual, _ := readRet(t, c2, false)
	if seq != 3 || status != StatusOK || actual != 2 {
		t.Fatalf("bad DAP OUT reply: seq=%d status=%d actual=%d", seq, status, actual)
	}
	sendSubmit(t, c2, 4, DirIn, 1, 512, [8]byte{}, nil)
	_, seq, status, actual, dapIn := readRet(t, c2, true)
	if seq != 4 || status != StatusOK || string(dapIn[2:]) != "2.1.1" {
		t.Fatalf("bad DAP IN reply: seq=%d status=%d data=%x", seq, status, dapIn)
	}

	// 6. CDC SET_LINE_CODING + UART Bulk OUT/IN loopback
	lc := []byte{0x00, 0xC2, 0x01, 0x00, 0x00, 0x00, 0x08} // 115200 8N1
	sendSubmit(t, c2, 5, DirOut, 0, 7, [8]byte{0x21, 0x20, 0x00, 0x00, 0x01, 0x00, 0x07, 0x00}, lc)
	_, _, status, _, _ = readRet(t, c2, false)
	if status != StatusOK || backend.lastBaud.Load() != 115200 {
		t.Fatalf("CDC line coding failed: status=%d baud=%d", status, backend.lastBaud.Load())
	}
	sendSubmit(t, c2, 6, DirOut, 3, 4, [8]byte{}, []byte("ping"))
	_, _, status, _, _ = readRet(t, c2, false)
	if status != StatusOK {
		t.Fatalf("CDC OUT failed: %d", status)
	}
	sendSubmit(t, c2, 7, DirIn, 3, 64, [8]byte{}, nil)
	_, _, status, _, uartIn := readRet(t, c2, true)
	if status != StatusOK || string(uartIn) != "ping" {
		t.Fatalf("CDC IN loopback failed: status=%d data=%q", status, string(uartIn))
	}

	// 7. Pending IN URB + CMD_UNLINK cancellation
	sendSubmit(t, c2, 8, DirIn, 1, 512, [8]byte{}, nil)
	expectUnlink(t, c2, 9, 8, StatusECONNRESET)
	expectUnlink(t, c2, 10, 8, StatusOK)
}

func TestHIDModeFallbackPadding(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	profile := BuildDeviceProfile(ModeHID, false, "HID-0001")
	srv := NewServer(profile, newFakeBackend(), nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()

	var reqImp [40]byte
	binary.BigEndian.PutUint16(reqImp[0:2], Version)
	binary.BigEndian.PutUint16(reqImp[2:4], OpReqImport)
	copy(reqImp[8:], []byte("1-1"))
	_, _ = c.Write(reqImp[:])
	_, _ = io.ReadFull(c, make([]byte, 8+312))

	// GET_DESCRIPTOR(HID REPORT = 0x22)
	sendSubmit(t, c, 1, DirIn, 0, 64, [8]byte{0x81, 0x06, 0x00, 0x22, 0x00, 0x00, 0x40, 0x00}, nil)
	_, _, status, _, rdesc := readRet(t, c, true)
	if status != StatusOK || len(rdesc) != len(profile.HIDReportDesc) {
		t.Fatalf("bad HID report desc: status=%d len=%d", status, len(rdesc))
	}

	// DAP_Info should return fixed 64-byte HID report
	out := make([]byte, 64)
	out[0], out[1] = 0x00, 0x04
	sendSubmit(t, c, 2, DirOut, 1, 64, [8]byte{}, out)
	_, _, status, _, _ = readRet(t, c, false)
	if status != StatusOK {
		t.Fatalf("HID OUT failed: %d", status)
	}
	sendSubmit(t, c, 3, DirIn, 1, 64, [8]byte{}, nil)
	_, _, status, actual, in := readRet(t, c, true)
	if status != StatusOK || actual != 64 || string(in[2:7]) != "2.1.1" {
		t.Fatalf("HID IN failed: status=%d actual=%d data=%x", status, actual, in[:8])
	}
}

type controlledBackend struct {
	uartCh chan []byte
	mu     sync.Mutex
	gates  map[byte]chan struct{}
	errs   map[byte]error
	seen   []byte
	seenCh chan byte
}

func newControlledBackend() *controlledBackend {
	return &controlledBackend{
		uartCh: make(chan []byte, 4),
		gates:  make(map[byte]chan struct{}),
		errs:   make(map[byte]error),
		seenCh: make(chan byte, 16),
	}
}

func (b *controlledBackend) gate(id byte) chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	ch, ok := b.gates[id]
	if !ok {
		ch = make(chan struct{})
		b.gates[id] = ch
	}
	return ch
}

func (b *controlledBackend) setErr(id byte, err error) {
	b.mu.Lock()
	b.errs[id] = err
	b.mu.Unlock()
}

func (b *controlledBackend) Connect(context.Context) error { return nil }
func (b *controlledBackend) WriteUART([]byte) error        { return nil }
func (b *controlledBackend) SetUARTLineCoding(uint32, uint8, uint8, uint8) error {
	return nil
}
func (b *controlledBackend) UARTReceiveChannel() <-chan []byte { return b.uartCh }
func (b *controlledBackend) Disconnect()                       {}

func (b *controlledBackend) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	id := cmd[1]
	b.mu.Lock()
	b.seen = append(b.seen, id)
	err := b.errs[id]
	b.mu.Unlock()
	b.seenCh <- id
	select {
	case <-b.gate(id):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	return []byte{cmd[0], id, 0xEE}, nil
}

func dialAndImport(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	var reqImp [40]byte
	binary.BigEndian.PutUint16(reqImp[0:2], Version)
	binary.BigEndian.PutUint16(reqImp[2:4], OpReqImport)
	copy(reqImp[8:], []byte("1-1"))
	if _, err := c.Write(reqImp[:]); err != nil {
		t.Fatalf("write import: %v", err)
	}
	if _, err := io.ReadFull(c, make([]byte, 8+312)); err != nil {
		t.Fatalf("read import: %v", err)
	}
	return c
}

func TestDAPPipeliningOverlapAndFIFOOrder(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend := newControlledBackend()
	profile := BuildDeviceProfile(ModeWinUSB, false, "PIPE-0001")
	profile.DapPacketCount = 4
	srv := NewServer(profile, backend, nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	c := dialAndImport(t, ln.Addr().String())
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))

	// Submit 4 OUT URBs while every backend call is blocked; all 4 OUT URBs must ack immediately.
	for i := uint32(1); i <= 4; i++ {
		sendSubmit(t, c, i, DirOut, 1, 2, [8]byte{}, []byte{0x05, byte(i)})
	}
	for i := uint32(1); i <= 4; i++ {
		cmd, seq, status, actual, _ := readRet(t, c, false)
		if cmd != RetSubmit || seq != i || status != StatusOK || actual != 2 {
			t.Fatalf("OUT %d ack bad: cmd=%x seq=%d status=%d actual=%d", i, cmd, seq, status, actual)
		}
	}

	// Pre-post 4 IN URBs, then release backend replies in REVERSE order (4, 3, 2, 1).
	for i := uint32(11); i <= 14; i++ {
		sendSubmit(t, c, i, DirIn, 1, 512, [8]byte{}, nil)
	}
	for id := byte(4); id >= 1; id-- {
		close(backend.gate(id))
		time.Sleep(5 * time.Millisecond)
	}

	for i := uint32(1); i <= 4; i++ {
		cmd, seq, status, actual, payload := readRet(t, c, true)
		if cmd != RetSubmit || seq != 10+i || status != StatusOK || actual != 3 || payload[1] != byte(i) {
			t.Fatalf("IN %d out of FIFO order: cmd=%x seq=%d status=%d payload=%x", i, cmd, seq, status, payload)
		}
	}
}

func TestDAPPipelineBackpressureErrorAndUnlink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend := newControlledBackend()
	backend.setErr(2, errors.New("boom"))
	profile := BuildDeviceProfile(ModeWinUSB, false, "PIPE-0002")
	profile.DapPacketCount = 2
	srv := NewServer(profile, backend, nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	c := dialAndImport(t, ln.Addr().String())
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))

	// Submit 4 OUT URBs with window=2: only #1 and #2 should ack before IN frees slots.
	for i := uint32(1); i <= 4; i++ {
		sendSubmit(t, c, i, DirOut, 1, 2, [8]byte{}, []byte{0x05, byte(i)})
	}
	for i := uint32(1); i <= 2; i++ {
		_, seq, status, _, _ := readRet(t, c, false)
		if seq != i || status != StatusOK {
			t.Fatalf("expected immediate ack for %d, got seq=%d status=%d", i, seq, status)
		}
	}

	// Cancel #4 while it is waiting behind #3 in the full window; it must unlink immediately.
	expectUnlink(t, c, 90, 4, StatusECONNRESET)

	// Pre-post IN #11 and #12, unlink #12 while #11 is still blocked.
	sendSubmit(t, c, 11, DirIn, 1, 512, [8]byte{}, nil)
	sendSubmit(t, c, 12, DirIn, 1, 512, [8]byte{}, nil)
	expectUnlink(t, c, 91, 12, StatusECONNRESET)

	// Release #1 -> IN #11 finishes and frees a window slot so OUT #3 immediately acks.
	close(backend.gate(1))
	gotIn11, gotOut3 := false, false
	for range 2 {
		var hdr [48]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			t.Fatalf("read hdr: %v", err)
		}
		seq := binary.BigEndian.Uint32(hdr[4:8])
		status := int32(binary.BigEndian.Uint32(hdr[20:24]))
		actual := binary.BigEndian.Uint32(hdr[24:28])
		if seq == 11 {
			payload := make([]byte, actual)
			if _, err := io.ReadFull(c, payload); err != nil {
				t.Fatalf("read payload 11: %v", err)
			}
			if status != StatusOK || len(payload) != 3 || payload[1] != 1 {
				t.Fatalf("bad IN 11: status=%d payload=%x", status, payload)
			}
			gotIn11 = true
		} else if seq == 3 {
			if status != StatusOK || actual != 2 {
				t.Fatalf("bad OUT 3: status=%d actual=%d", status, actual)
			}
			gotOut3 = true
		} else {
			t.Fatalf("unexpected seq %d", seq)
		}
	}
	if !gotIn11 || !gotOut3 {
		t.Fatalf("expected IN 11 and OUT 3, got in11=%v out3=%v", gotIn11, gotOut3)
	}

	// Release #2 (configured to fail) -> IN #13 must receive StatusEPROTO.
	sendSubmit(t, c, 13, DirIn, 1, 512, [8]byte{}, nil)
	close(backend.gate(2))
	_, seq, status, _, _ := readRet(t, c, false)
	if seq != 13 || status != StatusEPROTO {
		t.Fatalf("expected IN 13 StatusEPROTO, got seq=%d status=%d", seq, status)
	}

	// Release #3 -> IN #14 succeeds.
	sendSubmit(t, c, 14, DirIn, 1, 512, [8]byte{}, nil)
	close(backend.gate(3))
	_, seq, status, _, payload := readRet(t, c, true)
	if seq != 14 || status != StatusOK || len(payload) != 3 || payload[1] != 3 {
		t.Fatalf("bad IN 14: seq=%d status=%d payload=%x", seq, status, payload)
	}
}

type largeRespBackend struct {
	uartCh chan []byte
	resp   []byte
}

func (b *largeRespBackend) Connect(context.Context) error                       { return nil }
func (b *largeRespBackend) WriteUART([]byte) error                              { return nil }
func (b *largeRespBackend) SetUARTLineCoding(uint32, uint8, uint8, uint8) error { return nil }
func (b *largeRespBackend) UARTReceiveChannel() <-chan []byte                   { return b.uartCh }
func (b *largeRespBackend) Disconnect()                                         {}
func (b *largeRespBackend) ExecDAP(_ context.Context, cmd []byte) ([]byte, error) {
	if cmd[0] == 0x7F {
		return append([]byte(nil), b.resp...), nil
	}
	return []byte{cmd[0], 0x55}, nil
}

func TestDAPSplitBulkInRetainsTail(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	big := make([]byte, 1033)
	for i := range big {
		big[i] = byte(i * 7)
	}
	profile := BuildDeviceProfile(ModeWinUSB, false, "SPLIT-0001")
	profile.DapPacketSize = 1088
	profile.DapPacketCount = 4
	srv := NewServer(profile, &largeRespBackend{uartCh: make(chan []byte, 1), resp: big}, nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	c := dialAndImport(t, ln.Addr().String())
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))

	sendSubmit(t, c, 1, DirOut, 1, 2, [8]byte{}, []byte{0x7F, 0x01})
	sendSubmit(t, c, 2, DirOut, 1, 2, [8]byte{}, []byte{0x00, 0x04})
	for i := uint32(1); i <= 2; i++ {
		_, seq, status, _, _ := readRet(t, c, false)
		if seq != i || status != StatusOK {
			t.Fatalf("OUT %d failed: seq=%d status=%d", i, seq, status)
		}
	}

	// Simulate WinUSB splitting WinUsb_ReadPipe(1088) into 1024 + 512 URBs.
	sendSubmit(t, c, 10, DirIn, 1, 1024, [8]byte{}, nil)
	_, seq, status, actual, part1 := readRet(t, c, true)
	if seq != 10 || status != StatusOK || actual != 1024 {
		t.Fatalf("part1 bad: seq=%d status=%d actual=%d", seq, status, actual)
	}
	sendSubmit(t, c, 11, DirIn, 1, 512, [8]byte{}, nil)
	_, seq, status, actual, part2 := readRet(t, c, true)
	if seq != 11 || status != StatusOK || actual != 9 {
		t.Fatalf("part2 bad: seq=%d status=%d actual=%d", seq, status, actual)
	}
	if !bytes.Equal(append(part1, part2...), big) {
		t.Fatalf("reassembled 1033B response mismatch")
	}

	// Following response must remain aligned.
	sendSubmit(t, c, 12, DirIn, 1, 512, [8]byte{}, nil)
	_, seq, status, actual, next := readRet(t, c, true)
	if seq != 12 || status != StatusOK || actual != 2 || next[0] != 0x00 || next[1] != 0x55 {
		t.Fatalf("next response misaligned: seq=%d status=%d data=%x", seq, status, next)
	}
}

type offlineMaintainerBackend struct {
	uartCh      chan []byte
	startedOnce sync.Once
	startedCh   chan struct{}
	stoppedCh   chan struct{}
	connectErr  bool
}

func (b *offlineMaintainerBackend) Connect(context.Context) error {
	b.connectErr = true
	return errors.New("synchronous Connect should not run when SessionMaintainer is implemented")
}
func (b *offlineMaintainerBackend) StartSession(ctx context.Context) {
	b.startedOnce.Do(func() { close(b.startedCh) })
	go func() {
		<-ctx.Done()
		close(b.stoppedCh)
	}()
}
func (b *offlineMaintainerBackend) ExecDAP(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("probe offline")
}
func (b *offlineMaintainerBackend) WriteUART([]byte) error                              { return nil }
func (b *offlineMaintainerBackend) SetUARTLineCoding(uint32, uint8, uint8, uint8) error { return nil }
func (b *offlineMaintainerBackend) UARTReceiveChannel() <-chan []byte                   { return b.uartCh }
func (b *offlineMaintainerBackend) Disconnect()                                         {}

func TestSessionMaintainerImmediateImportWhenOffline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	backend := &offlineMaintainerBackend{
		uartCh:    make(chan []byte, 1),
		startedCh: make(chan struct{}),
		stoppedCh: make(chan struct{}),
	}
	profile := BuildDeviceProfile(ModeWinUSB, true, "ESP32S3-NET-0001")
	srv := NewServer(profile, backend, nil)
	go func() { _ = srv.Serve(ctx, ln) }()

	if srv.AttachedCount() != 0 {
		t.Fatalf("expected initial AttachedCount=0, got %d", srv.AttachedCount())
	}

	c := dialAndImport(t, ln.Addr().String())
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))

	select {
	case <-backend.startedCh:
	case <-time.After(time.Second):
		t.Fatalf("StartSession was not invoked on OP_REQ_IMPORT")
	}
	if backend.connectErr {
		t.Fatalf("synchronous Connect should not have been called")
	}

	// Control descriptors are served locally so Windows PnP enumerates the virtual USB device immediately.
	sendSubmit(t, c, 1, DirIn, 0, 18, [8]byte{0x80, 0x06, 0x00, 0x01, 0x00, 0x00, 0x12, 0x00}, nil)
	_, seq, status, actual, desc := readRet(t, c, true)
	if seq != 1 || status != StatusOK || actual != 18 || desc[1] != 0x01 {
		t.Fatalf("GET_DESCRIPTOR(DEVICE) failed while probe offline: seq=%d status=%d actual=%d", seq, status, actual)
	}
	if srv.AttachedCount() != 1 {
		t.Fatalf("expected AttachedCount=1, got %d", srv.AttachedCount())
	}

	_ = c.Close()
	select {
	case <-backend.stoppedCh:
	case <-time.After(time.Second):
		t.Fatalf("session context was not cancelled on detach")
	}
	deadline := time.Now().Add(time.Second)
	for srv.AttachedCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.AttachedCount() != 0 {
		t.Fatalf("expected AttachedCount=0 after detach, got %d", srv.AttachedCount())
	}
}
