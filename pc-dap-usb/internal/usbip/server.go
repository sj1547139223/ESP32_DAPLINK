package usbip

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// PendingDAPResult tracks an in-flight CMSIS-DAP command transmitted in FIFO order.
type PendingDAPResult interface {
	Wait(ctx context.Context) ([]byte, error)
}

// PipelinedDAPBackend may be implemented by ProbeBackend to submit one or more
// CMSIS-DAP commands without waiting for responses, keeping wire submission ordered.
type PipelinedDAPBackend interface {
	SubmitDAPBatch(ctx context.Context, cmds [][]byte) ([]PendingDAPResult, error)
}

// DAPAbortBackend sends DAP_TransferAbort without reserving or waiting for a response.
type DAPAbortBackend interface {
	AbortDAP(context.Context) error
}

// SessionMaintainer may be implemented by ProbeBackend to warm and auto-reconnect
// the remote probe tunnel in the background so USB/IP IMPORT succeeds immediately
// and the virtual USB device stays stably mounted across wireless drops.
type SessionMaintainer interface {
	StartSession(ctx context.Context)
}

// ProbeBackend abstracts the remote ESP32-S3 DAPLink over LAN or Tailcat.
type ProbeBackend interface {
	Connect(ctx context.Context) error
	ExecDAP(ctx context.Context, cmd []byte) ([]byte, error)
	WriteUART(data []byte) error
	SetUARTLineCoding(baud uint32, stopBits, parity, dataBits uint8) error
	UARTReceiveChannel() <-chan []byte
	Disconnect()
}

// Server exposes a virtual USB CMSIS-DAP (and optional CDC) device over local USB/IP.
type Server struct {
	profile  *DeviceProfile
	backend  ProbeBackend
	logf     func(format string, args ...any)
	attached atomic.Int32
}

// AttachedCount returns the number of currently imported virtual USB sessions.
func (s *Server) AttachedCount() int {
	return int(s.attached.Load())
}

func NewServer(profile *DeviceProfile, backend ProbeBackend, logf func(string, ...any)) *Server {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Server{
		profile: profile,
		backend: backend,
		logf:    logf,
	}
}

// Serve accepts USB/IP client connections on ln until ctx is cancelled.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}

	br := bufio.NewReaderSize(conn, 16384)
	var opHdr [8]byte
	if _, err := io.ReadFull(br, opHdr[:]); err != nil {
		return
	}
	ver := binary.BigEndian.Uint16(opHdr[0:2])
	op := binary.BigEndian.Uint16(opHdr[2:4])
	if ver != Version {
		s.logf("usbip: unsupported protocol version 0x%04x", ver)
		return
	}

	switch op {
	case OpReqDevlist:
		if err := writeOpRepDevlist(conn, []DeviceSummary{s.profile.Summary}); err != nil {
			s.logf("usbip: OP_REP_DEVLIST write error: %v", err)
		}
		return

	case OpReqImport:
		var busidRaw [32]byte
		if _, err := io.ReadFull(br, busidRaw[:]); err != nil {
			return
		}
		busID := trimCString(busidRaw[:])
		if busID != s.profile.Summary.BusID {
			s.logf("usbip: import requested unknown busid %q", busID)
			_ = writeOpRepImport(conn, 1, nil)
			return
		}
		if !s.attached.CompareAndSwap(0, 1) {
			_ = writeOpRepImport(conn, 1, nil)
			return
		}
		defer s.attached.Store(0)
		var cancelMaint context.CancelFunc
		if sm, ok := s.backend.(SessionMaintainer); ok {
			if err := writeOpRepImport(conn, 0, &s.profile.Summary); err != nil {
				return
			}
			var maintCtx context.Context
			maintCtx, cancelMaint = context.WithCancel(ctx)
			sm.StartSession(maintCtx)
		} else {
			connectCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := s.backend.Connect(connectCtx)
			cancel()
			if err != nil {
				s.logf("usbip: probe backend connect failed during IMPORT: %v", err)
				_ = writeOpRepImport(conn, 1, nil)
				return
			}
			if err := writeOpRepImport(conn, 0, &s.profile.Summary); err != nil {
				s.backend.Disconnect()
				return
			}
		}
		s.logf("usbip: virtual %s device attached (busid=%s, with_cdc=%v)",
			s.profile.Mode, busID, s.profile.WithCDC)
		s.serveAttachedSession(ctx, conn, br)
		if cancelMaint != nil {
			cancelMaint()
		}
		s.backend.Disconnect()
		s.logf("usbip: virtual device detached")

	default:
		s.logf("usbip: unsupported op 0x%04x", op)
	}
}

type queuedURB struct {
	hdr    URBHeader
	data   []byte
	queue  *urbQueue
	cancel context.CancelFunc
}

func (u *queuedURB) isAbort() bool {
	return len(u.data) != 0 && u.data[0] == 0x07
}

type urbQueue struct {
	items []*queuedURB
	wake  chan struct{}
}

func (q *urbQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *urbQueue) pop() *queuedURB {
	u := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	return u
}

type dapRespSlot struct {
	done chan struct{}
	hid  bool
	resp []byte
	err  error

	// Guarded by attachedSession.mu.
	abandoned  bool // the read waiting for this response was cancelled
	delivering bool // an IN URB has been taken for it
}

func (s *dapRespSlot) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *dapRespSlot) complete(resp []byte, err error) {
	if s.hid && err == nil {
		padded := make([]byte, 64)
		copy(padded, resp)
		resp = padded
	}
	s.resp = resp
	s.err = err
	close(s.done)
}

type attachedSession struct {
	server  *Server
	conn    net.Conn
	writeMu sync.Mutex

	ctx          context.Context
	workers      sync.WaitGroup
	mu           sync.Mutex
	pending      map[uint32]*queuedURB
	out, in, cdc urbQueue
	respQ        []*dapRespSlot

	lineCode [7]byte
}

func (s *Server) serveAttachedSession(parentCtx context.Context, conn net.Conn, br *bufio.Reader) {
	sessCtx, cancel := context.WithCancel(parentCtx)
	sess := &attachedSession{
		server:  s,
		conn:    conn,
		ctx:     sessCtx,
		pending: make(map[uint32]*queuedURB),
		out:     urbQueue{wake: make(chan struct{}, 1)},
		in:      urbQueue{wake: make(chan struct{}, 1)},
	}
	defer func() {
		cancel()
		_ = conn.Close()
		sess.workers.Wait()
	}()
	sess.workers.Go(sess.dapOutLoop)
	sess.workers.Go(sess.dapInLoop)
	if s.profile.WithCDC {
		sess.cdc.wake = make(chan struct{}, 1)
		sess.workers.Go(sess.cdcInLoop)
	}
	// Default CDC line coding: 115200 8N1
	binary.LittleEndian.PutUint32(sess.lineCode[0:4], 115200)
	sess.lineCode[4] = 0 // 1 stop bit
	sess.lineCode[5] = 0 // no parity
	sess.lineCode[6] = 8 // 8 data bits

	for {
		hdr, err := readURBHeader(br)
		if err != nil {
			return
		}
		switch hdr.Command {
		case CmdSubmit:
			var outData []byte
			if hdr.Direction == DirOut && hdr.TransferBufferLength > 0 {
				if hdr.TransferBufferLength > 65536 {
					return
				}
				outData = make([]byte, hdr.TransferBufferLength)
				if _, err := io.ReadFull(br, outData); err != nil {
					return
				}
			}
			sess.handleSubmit(hdr, outData)

		case CmdUnlink:
			sess.handleUnlink(hdr)
		}
	}
}

func (sess *attachedSession) writePacket(pkt []byte) {
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	_, _ = sess.conn.Write(pkt)
}

func (sess *attachedSession) enqueue(q *urbQueue, hdr URBHeader, data []byte) {
	u := &queuedURB{hdr: hdr, data: data, queue: q}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.pending[hdr.SeqNum] = u
	if q != nil {
		switch {
		case q == &sess.in:
			// Reading again reclaims a response whose read was cancelled.
			if i := slices.IndexFunc(sess.respQ, func(s *dapRespSlot) bool { return s.abandoned }); i >= 0 {
				sess.respQ[i].abandoned = false
			}
		case q == &sess.out && !u.isAbort():
			sess.dropAbandonedLocked()
		}
		q.items = append(q.items, u)
		q.signal()
	}
}

// A debugger that cancels a read and sends another command has given up on that
// response. Keeping it would answer every later command with the previous reply,
// which is how one network stall breaks a whole debug session.
func (sess *attachedSession) dropAbandonedLocked() {
	before := len(sess.respQ)
	sess.respQ = slices.DeleteFunc(sess.respQ, func(s *dapRespSlot) bool { return s.abandoned })
	if n := before - len(sess.respQ); n > 0 {
		sess.server.logf("usbip: discarded %d late DAP reply the debugger stopped waiting for", n)
		sess.in.signal()
	}
}

// abandonReadLocked marks the response the n-th queued read was waiting for.
func (sess *attachedSession) abandonReadLocked(n int) {
	for _, slot := range sess.respQ {
		if slot.abandoned || slot.delivering {
			continue
		}
		if n == 0 {
			slot.abandoned = true
			return
		}
		n--
	}
}

// Claim and write under the same write lock so a late UNLINK cannot overtake RET_SUBMIT.
func (sess *attachedSession) complete(u *queuedURB, status int32, actual uint32, data []byte) bool {
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	seq := u.hdr.SeqNum
	sess.mu.Lock()
	if sess.pending[seq] != u {
		sess.mu.Unlock()
		return false
	}
	delete(sess.pending, seq)
	sess.mu.Unlock()
	_, _ = sess.conn.Write(encodeRetSubmit(seq, status, actual, data))
	return true
}

func (sess *attachedSession) handleUnlink(hdr URBHeader) {
	sess.mu.Lock()
	u := sess.pending[hdr.UnlinkSeqNum]
	if u != nil {
		delete(sess.pending, hdr.UnlinkSeqNum)
		if q := u.queue; q != nil {
			if i := slices.Index(q.items, u); i >= 0 {
				q.items = slices.Delete(q.items, i, i+1)
				if q == &sess.in {
					sess.abandonReadLocked(i)
				}
				q.signal()
			}
		}
	}
	sess.mu.Unlock()

	status := StatusOK
	if u != nil {
		if u.cancel != nil {
			u.cancel()
		}
		// Linux USB/IP completes a cancelled URB with RET_UNLINK alone.
		status = StatusECONNRESET
	}
	sess.writePacket(encodeRetUnlink(hdr.SeqNum, status))
}

func (sess *attachedSession) handleSubmit(hdr URBHeader, outData []byte) {
	ep := hdr.Endpoint & 0x0F
	cdc := sess.server.profile.WithCDC
	switch {
	case ep == 0:
		sess.handleControl(hdr, outData)
	case ep == (uint32(EpDapOut)&0x0F) && hdr.Direction == DirOut:
		sess.enqueue(&sess.out, hdr, outData)
	case ep == (uint32(EpDapIn)&0x0F) && hdr.Direction == DirIn:
		sess.enqueue(&sess.in, hdr, nil)
	case cdc && ep == (uint32(EpCdcOut)&0x0F) && hdr.Direction == DirOut:
		if err := sess.server.backend.WriteUART(outData); err != nil {
			sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusEPIPE, 0, nil))
		} else {
			sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusOK, uint32(len(outData)), nil))
		}
	case cdc && ep == (uint32(EpCdcIn)&0x0F) && hdr.Direction == DirIn:
		sess.enqueue(&sess.cdc, hdr, nil)
	case cdc && ep == (uint32(EpCdcNotif)&0x0F) && hdr.Direction == DirIn:
		// Notifications remain pending until unlink or detach.
		sess.enqueue(nil, hdr, nil)
	default:
		sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusEPIPE, 0, nil))
	}
}

func (sess *attachedSession) nextBatch(windowSize int) []*queuedURB {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	q := &sess.out
	free := windowSize - len(sess.respQ)
	if free == 0 {
		// Only an abort can pass commands blocked on the response window.
		if i := slices.IndexFunc(q.items, (*queuedURB).isAbort); i >= 0 {
			abort := q.items[i]
			q.items = slices.Delete(q.items, i, i+1)
			return []*queuedURB{abort}
		}
		return nil
	}
	var batch []*queuedURB
	for len(q.items) > 0 && len(batch) < free {
		if q.items[0].isAbort() {
			if len(batch) == 0 {
				return []*queuedURB{q.pop()}
			}
			break
		}
		batch = append(batch, q.pop())
	}
	return batch
}

func (sess *attachedSession) submitAbort(u *queuedURB) {
	sess.mu.Lock()
	if sess.pending[u.hdr.SeqNum] != u {
		sess.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(sess.ctx)
	u.cancel = cancel
	sess.mu.Unlock()
	defer cancel()

	ab, ok := sess.server.backend.(DAPAbortBackend)
	if !ok || ab.AbortDAP(ctx) != nil {
		sess.complete(u, StatusEPIPE, 0, nil)
		return
	}
	sess.complete(u, StatusOK, uint32(len(u.data)), nil)
}

func (sess *attachedSession) dapOutLoop() {
	backend := sess.server.backend
	pbe, hasPipeline := backend.(PipelinedDAPBackend)
	hid := sess.server.profile.Mode == ModeHID
	windowSize := int(sess.server.profile.DapPacketCount)
	if nc, ok := backend.(interface{ NegotiatedPacketCount() uint8 }); ok {
		if n := int(nc.NegotiatedPacketCount()); n > 0 {
			windowSize = n
		}
	}
	if hid {
		windowSize = 1
	}
	windowSize = min(16, max(1, windowSize))
	for sess.ctx.Err() == nil {
		batch := sess.nextBatch(windowSize)
		if len(batch) == 0 {
			select {
			case <-sess.ctx.Done():
				return
			case <-sess.out.wake:
				continue
			}
		}

		if u := batch[0]; u.isAbort() {
			sess.submitAbort(u)
			continue
		}

		cmds := make([][]byte, 0, len(batch))
		slots := make([]*dapRespSlot, 0, len(batch))
		for _, u := range batch {
			if sess.complete(u, StatusOK, uint32(len(u.data)), nil) {
				cmds = append(cmds, u.data)
				slots = append(slots, &dapRespSlot{done: make(chan struct{}), hid: hid})
			}
		}
		if len(cmds) == 0 {
			continue
		}
		sess.mu.Lock()
		sess.respQ = append(sess.respQ, slots...)
		sess.mu.Unlock()
		sess.in.signal()

		if hasPipeline {
			pendings, err := pbe.SubmitDAPBatch(sess.ctx, cmds)
			if err == nil && len(pendings) != len(slots) {
				err = errors.New("DAP backend returned wrong batch size")
			}
			if err != nil {
				for _, slot := range slots {
					slot.complete(nil, err)
				}
				continue
			}
			for i, p := range pendings {
				sess.workers.Go(func() {
					resp, err := p.Wait(sess.ctx)
					slots[i].complete(resp, err)
				})
			}
		} else {
			for i, cmd := range cmds {
				sess.workers.Go(func() {
					resp, err := backend.ExecDAP(sess.ctx, cmd)
					slots[i].complete(resp, err)
				})
			}
		}
	}
}

func (sess *attachedSession) dapInLoop() {
	for sess.ctx.Err() == nil {
		sess.mu.Lock()
		var ready <-chan struct{}
		if len(sess.in.items) > 0 && len(sess.respQ) > 0 {
			ready = sess.respQ[0].done
		}
		sess.mu.Unlock()

		select {
		case <-sess.ctx.Done():
			return
		case <-sess.in.wake:
			continue
		case <-ready:
		}

		sess.mu.Lock()
		// The head may have changed while waiting, if an abandoned reply was dropped.
		if len(sess.in.items) == 0 || len(sess.respQ) == 0 || !sess.respQ[0].isDone() {
			sess.mu.Unlock()
			continue
		}
		u := sess.in.pop()
		slot := sess.respQ[0]
		slot.delivering = true
		sess.mu.Unlock()

		status := StatusOK
		resp := slot.resp
		if slot.err != nil {
			resp = nil
			if errors.Is(slot.err, context.Canceled) {
				status = StatusECONNRESET
			} else {
				status = StatusEPROTO
				sess.server.logf("dap-mux ExecDAP error: %v", slot.err)
			}
		}
		n := min(uint32(len(resp)), u.hdr.TransferBufferLength)
		sent := sess.complete(u, status, n, resp[:n])
		sess.mu.Lock()
		slot.delivering = false
		if !sent {
			slot.abandoned = true
			sess.mu.Unlock()
			continue
		}
		if int(n) < len(resp) {
			// WinUSB can split a single DAP response over multiple IN URBs.
			slot.resp = resp[n:]
			sess.mu.Unlock()
			continue
		}
		sess.respQ[0] = nil
		sess.respQ = sess.respQ[1:]
		sess.mu.Unlock()
		sess.out.signal()
	}
}

func (sess *attachedSession) cdcInLoop() {
	uart := sess.server.backend.UARTReceiveChannel()
	var tail []byte
	open := true
	for sess.ctx.Err() == nil {
		sess.mu.Lock()
		var receive <-chan []byte
		if len(sess.cdc.items) > 0 {
			length := sess.cdc.items[0].hdr.TransferBufferLength
			if len(tail) > 0 || !open || length == 0 {
				u := sess.cdc.pop()
				sess.mu.Unlock()
				if !open {
					sess.complete(u, StatusEPIPE, 0, nil)
					continue
				}
				n := min(uint32(len(tail)), length)
				if sess.complete(u, StatusOK, n, tail[:n]) {
					tail = tail[n:]
				}
				continue
			}
			receive = uart
		}
		sess.mu.Unlock()

		select {
		case <-sess.ctx.Done():
			return
		case <-sess.cdc.wake:
		case tail, open = <-receive:
		}
	}
}

func (sess *attachedSession) handleControl(hdr URBHeader, outData []byte) {
	bmReqType := hdr.Setup[0]
	bRequest := hdr.Setup[1]
	wValue := binary.LittleEndian.Uint16(hdr.Setup[2:4])
	wIndex := binary.LittleEndian.Uint16(hdr.Setup[4:6])
	wLength := binary.LittleEndian.Uint16(hdr.Setup[6:8])

	reqType := (bmReqType >> 5) & 0x03
	p := sess.server.profile

	replyIn := func(data []byte) {
		if int(wLength) < len(data) {
			data = data[:wLength]
		}
		if int(hdr.TransferBufferLength) < len(data) {
			data = data[:hdr.TransferBufferLength]
		}
		sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusOK, uint32(len(data)), data))
	}
	replyOutOK := func() {
		sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusOK, uint32(len(outData)), nil))
	}
	stall := func() {
		sess.writePacket(encodeRetSubmit(hdr.SeqNum, StatusEPIPE, 0, nil))
	}

	switch reqType {
	case 0: // Standard USB Request
		switch bRequest {
		case 0x00: // GET_STATUS
			replyIn([]byte{0x00, 0x00})
		case 0x01, 0x03: // CLEAR_FEATURE / SET_FEATURE
			replyOutOK()
		case 0x06: // GET_DESCRIPTOR
			descType := uint8(wValue >> 8)
			descIdx := uint8(wValue & 0xFF)
			switch descType {
			case 0x01: // DEVICE
				replyIn(p.DeviceDesc)
			case 0x02: // CONFIGURATION
				replyIn(p.ConfigDesc)
			case 0x03: // STRING
				if sdesc, ok := p.Strings[descIdx]; ok {
					replyIn(sdesc)
				} else {
					stall()
				}
			case 0x06: // DEVICE_QUALIFIER
				replyIn(p.QualifierDesc)
			case 0x0F: // BOS (for WinUSB MS OS 2.0)
				if len(p.BOSDesc) > 0 {
					replyIn(p.BOSDesc)
				} else {
					stall()
				}
			case 0x22: // HID REPORT
				if len(p.HIDReportDesc) > 0 {
					replyIn(p.HIDReportDesc)
				} else {
					stall()
				}
			default:
				stall()
			}
		case 0x08: // GET_CONFIGURATION
			replyIn([]byte{1})
		case 0x09: // SET_CONFIGURATION
			replyOutOK()
		case 0x0A: // GET_INTERFACE
			replyIn([]byte{0})
		case 0x0B: // SET_INTERFACE
			replyOutOK()
		default:
			stall()
		}

	case 1: // Class Request (HID / CDC)
		if bRequest >= 0x20 && bRequest <= 0x22 {
			if !p.WithCDC || wIndex != 1 {
				stall()
				return
			}
		} else if p.Mode != ModeHID || wIndex != 0 {
			stall()
			return
		}
		switch bRequest {
		case 0x0A: // HID SET_IDLE
			replyOutOK()
		case 0x02: // HID GET_IDLE
			replyIn([]byte{0})
		case 0x0B: // HID SET_PROTOCOL
			replyOutOK()
		case 0x03: // HID GET_PROTOCOL
			replyIn([]byte{1})
		case 0x01: // HID GET_REPORT
			replyIn(make([]byte, 64))
		case 0x09: // HID SET_REPORT
			if bmReqType != 0x21 || int(wLength) != len(outData) || len(outData) == 0 {
				stall()
				return
			}
			switch {
			case wValue == 0x0200 && wLength <= 64: // Output report, no report ID
				sess.enqueue(&sess.out, hdr, outData)
			case wValue == 0x0300 && wLength == 1: // Feature report
				replyOutOK()
			default:
				stall()
			}
		case 0x20: // CDC SET_LINE_CODING
			if bmReqType != 0x21 || wLength != 7 || len(outData) != 7 {
				stall()
				return
			}
			baud := binary.LittleEndian.Uint32(outData)
			if err := sess.server.backend.SetUARTLineCoding(baud, outData[4], outData[5], outData[6]); err != nil {
				sess.server.logf("usbip: CDC SET_LINE_CODING failed: %v", err)
				stall()
				return
			}
			copy(sess.lineCode[:], outData)
			replyOutOK()
		case 0x21: // CDC GET_LINE_CODING
			replyIn(sess.lineCode[:])
		case 0x22: // CDC SET_CONTROL_LINE_STATE
			replyOutOK()
		default:
			stall()
		}

	case 2: // Vendor Request (MS OS 2.0)
		if bRequest == VendorReqMSOS20 && wIndex == 7 && len(p.MSOS20Desc) > 0 {
			replyIn(p.MSOS20Desc)
			return
		}
		stall()

	default:
		stall()
	}
}

func trimCString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func FormatEndpointSummary(p *DeviceProfile) string {
	if p.WithCDC {
		return fmt.Sprintf("CMSIS-DAP (%s, %dB) + Virtual CDC Serial", p.Mode, p.DapPacketSize)
	}
	return fmt.Sprintf("CMSIS-DAP (%s, %dB)", p.Mode, p.DapPacketSize)
}
