package mux

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	Magic0          = 0xD4
	Magic1          = 0x50
	HeaderSize      = 6
	MaxFramePayload = 1500
	ProtocolVersion = 1
	DefaultMuxPort  = 3240

	ChControl  uint8 = 0x00
	ChDAP      uint8 = 0x01
	ChUARTData uint8 = 0x02
	ChUARTCtrl uint8 = 0x03
	ChRTTData  uint8 = 0x04

	CtrlHelloReq  uint8 = 0x01
	CtrlHelloResp uint8 = 0x02
	CtrlPing      uint8 = 0x03
	CtrlPong      uint8 = 0x04
	CtrlBusy      uint8 = 0x05

	CapSWD  uint8 = 1 << 0
	CapUART uint8 = 1 << 1
	CapRTT  uint8 = 1 << 2
)

// HelloConfig specifies the capabilities requested by the PC bridge.
type HelloConfig struct {
	ClientID    [16]byte
	PacketSize  uint16
	PacketCount uint8
	HIDMode     bool
	EnableUART  bool
}

// NegotiatedCaps reflects the capabilities confirmed by the ESP32 probe.
type NegotiatedCaps struct {
	ProbeID         string
	ProtocolVersion uint8
	PacketSize      uint16
	PacketCount     uint8
	Capabilities    uint8
	BoardName       string
}

// Client speaks the DAP-MUX v1 framing protocol over any net.Conn (LAN TCP or Tailcat IPv6 TCP).
type Client struct {
	conn    net.Conn
	writing chan struct{}

	helloCh chan NegotiatedCaps
	pongCh  chan []byte

	pendingMu sync.Mutex
	pending   map[uint8]chan []byte
	nextSeq   atomic.Uint32

	uartRxCh chan []byte

	lastRxNano        atomic.Int64
	keepaliveInterval time.Duration
	keepaliveTimeout  time.Duration
	kaOnce            sync.Once

	closeOnce sync.Once
	closedCh  chan struct{}
}

// NewClient wraps an established stream connection and starts the background reader.
func NewClient(conn net.Conn) *Client {
	if nd, ok := conn.(interface{ SetNoDelay(bool) error }); ok {
		_ = nd.SetNoDelay(true)
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(10 * time.Second)
	}
	c := &Client{
		conn:              conn,
		writing:           make(chan struct{}, 1),
		helloCh:           make(chan NegotiatedCaps, 1),
		pongCh:            make(chan []byte, 4),
		pending:           make(map[uint8]chan []byte),
		uartRxCh:          make(chan []byte, 64),
		keepaliveInterval: 10 * time.Second,
		keepaliveTimeout:  28 * time.Second,
		closedCh:          make(chan struct{}),
	}
	c.lastRxNano.Store(time.Now().UnixNano())
	go c.readLoop()
	return c
}

// SetKeepalive customizes post-HELLO idle CtrlPing interval and dead-peer timeout.
func (c *Client) SetKeepalive(interval, timeout time.Duration) {
	c.keepaliveInterval = interval
	c.keepaliveTimeout = timeout
}

func (c *Client) startKeepalive() {
	c.kaOnce.Do(func() {
		if c.keepaliveInterval <= 0 {
			return
		}
		go c.keepaliveLoop()
	})
}

func (c *Client) keepaliveLoop() {
	step := c.keepaliveInterval / 2
	if step <= 0 {
		step = 10 * time.Millisecond
	} else if step > 2*time.Second {
		step = 2 * time.Second
	}
	ticker := time.NewTicker(step)
	defer ticker.Stop()

	var lastPing time.Time
	for {
		select {
		case <-c.closedCh:
			return
		case <-ticker.C:
			now := time.Now()
			idle := now.Sub(time.Unix(0, c.lastRxNano.Load()))
			if c.keepaliveTimeout > 0 && idle >= c.keepaliveTimeout {
				_ = c.Close()
				return
			}
			if idle >= c.keepaliveInterval && now.Sub(lastPing) >= step {
				lastPing = now
				var token [8]byte
				binary.LittleEndian.PutUint64(token[:], uint64(now.UnixNano()))
				if err := c.writeFrame(context.Background(), ChControl, CtrlPing, token[:]); err != nil {
					_ = c.Close()
					return
				}
			}
		}
	}
}

// Close shuts down the underlying connection and unblocks all pending waiters.
func (c *Client) Close() error {
	var err error
	c.closeOnce.Do(func() {
		err = c.conn.Close()
		close(c.closedCh)
		c.failAllPending()
	})
	return err
}

// Closed returns a channel closed when the mux connection terminates.
func (c *Client) Closed() <-chan struct{} {
	return c.closedCh
}

func (c *Client) failAllPending() {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for seq, ch := range c.pending {
		close(ch)
		delete(c.pending, seq)
	}
}

func (c *Client) write(ctx context.Context, buf []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case c.writing <- struct{}{}:
		defer func() { <-c.writing }()
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closedCh:
		return net.ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// A partial frame poisons the stream. Close it instead of overwriting
	// the transport's independently refreshed direct-path deadline.
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	n, err := c.conn.Write(buf)
	if !stop() {
		return ctx.Err()
	}
	if err == nil && n != len(buf) {
		err = io.ErrShortWrite
	}
	if err != nil {
		_ = c.Close()
	}
	return err
}

func (c *Client) writeFrame(ctx context.Context, ch, flags uint8, payload []byte) error {
	if len(payload) > MaxFramePayload {
		return fmt.Errorf("mux frame payload too large: %d > %d", len(payload), MaxFramePayload)
	}
	buf := make([]byte, HeaderSize+len(payload))
	buf[0] = Magic0
	buf[1] = Magic1
	buf[2] = ch
	buf[3] = flags
	binary.LittleEndian.PutUint16(buf[4:6], uint16(len(payload)))
	copy(buf[HeaderSize:], payload)

	return c.write(ctx, buf)
}

func (c *Client) readLoop() {
	defer func() {
		_ = c.Close()
	}()
	br := bufio.NewReaderSize(c.conn, 16384)
	var hdr [HeaderSize]byte

	for {
		// Re-sync on magic bytes if needed.
		b0, err := br.ReadByte()
		if err != nil {
			return
		}
		if b0 != Magic0 {
			continue
		}
		b1, err := br.ReadByte()
		if err != nil {
			return
		}
		if b1 != Magic1 {
			continue
		}
		hdr[0] = b0
		hdr[1] = b1
		if _, err := io.ReadFull(br, hdr[2:]); err != nil {
			return
		}

		channel := hdr[2]
		flags := hdr[3]
		plen := int(binary.LittleEndian.Uint16(hdr[4:6]))
		if plen > MaxFramePayload {
			return
		}
		var payload []byte
		if plen > 0 {
			payload = make([]byte, plen)
			if _, err := io.ReadFull(br, payload); err != nil {
				return
			}
		}

		c.lastRxNano.Store(time.Now().UnixNano())
		c.dispatch(channel, flags, payload)
	}
}

func (c *Client) dispatch(channel, flags uint8, payload []byte) {
	switch channel {
	case ChControl:
		if flags == CtrlPing && len(payload) == 8 {
			_ = c.writeFrame(context.Background(), ChControl, CtrlPong, payload)
		} else if flags == CtrlBusy {
			select {
			case c.helloCh <- NegotiatedCaps{}:
			default:
			}
		} else if flags == CtrlHelloResp && len(payload) >= 6 {
			caps := NegotiatedCaps{
				ProtocolVersion: payload[0],
				PacketSize:      binary.LittleEndian.Uint16(payload[1:3]),
				PacketCount:     payload[3],
				Capabilities:    payload[4],
			}
			end := 6 + int(payload[5])
			if caps.ProtocolVersion != ProtocolVersion || end > len(payload) ||
				caps.PacketCount == 0 || caps.PacketCount > 16 || caps.PacketSize < 64 || caps.PacketSize > MaxFramePayload {
				_ = c.Close()
				return
			}
			caps.BoardName = string(payload[6:end])
			if len(payload) == end+12 {
				if id, err := hex.DecodeString(string(payload[end:])); err == nil {
					caps.ProbeID = hex.EncodeToString(id)
				}
			}
			select {
			case c.helloCh <- caps:
			default:
			}
		} else if flags == CtrlPong {
			select {
			case c.pongCh <- payload:
			default:
			}
		}

	case ChDAP:
		c.pendingMu.Lock()
		ch, ok := c.pending[flags]
		if ok {
			delete(c.pending, flags)
		}
		c.pendingMu.Unlock()
		if ok {
			ch <- payload
			close(ch)
		}

	case ChUARTData:
		if len(payload) == 0 {
			return
		}
		select {
		case c.uartRxCh <- payload:
		default:
			// Drop oldest chunk on UART overflow to keep stream fresh.
			select {
			case <-c.uartRxCh:
			default:
			}
			select {
			case c.uartRxCh <- payload:
			default:
			}
		}
	}
}

// Hello negotiates packet size, pipelining depth, and UART forwarding with the probe.
func (c *Client) Hello(ctx context.Context, cfg HelloConfig) (NegotiatedCaps, error) {
	if cfg.PacketSize < 64 {
		cfg.PacketSize = 64
	}
	if cfg.PacketCount < 1 {
		cfg.PacketCount = 1
	}
	req := make([]byte, 6)
	req[0] = ProtocolVersion
	binary.LittleEndian.PutUint16(req[1:3], cfg.PacketSize)
	req[3] = cfg.PacketCount
	if cfg.HIDMode {
		req[4] = 1
	}
	if cfg.EnableUART {
		req[5] = 1
	}
	if cfg.ClientID != [16]byte{} {
		req = append(req, cfg.ClientID[:]...)
	}
	if err := c.writeFrame(ctx, ChControl, CtrlHelloReq, req); err != nil {
		return NegotiatedCaps{}, err
	}
	select {
	case caps := <-c.helloCh:
		if caps.ProtocolVersion == 0 {
			return NegotiatedCaps{}, errors.New("probe busy: another DAP-MUX client is active")
		}
		c.lastRxNano.Store(time.Now().UnixNano())
		c.startKeepalive()
		return caps, nil
	case <-c.closedCh:
		return NegotiatedCaps{}, errors.New("mux connection closed during HELLO")
	case <-ctx.Done():
		return NegotiatedCaps{}, ctx.Err()
	}
}

// Ping measures end-to-end tunnel RTT to the ESP32 firmware.
func (c *Client) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	var token [8]byte
	binary.LittleEndian.PutUint64(token[:], uint64(start.UnixNano()))
	if err := c.writeFrame(ctx, ChControl, CtrlPing, token[:]); err != nil {
		return 0, err
	}
	select {
	case <-c.pongCh:
		return time.Since(start), nil
	case <-c.closedCh:
		return 0, errors.New("mux connection closed during PING")
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

// PendingDAP tracks a CMSIS-DAP command whose mux frame has been written.
type PendingDAP struct {
	client *Client
	seq    uint8
	respCh <-chan []byte
}

// Wait blocks until the matching DAP response arrives, ctx expires, or the mux closes.
func (p *PendingDAP) Wait(ctx context.Context) ([]byte, error) {
	select {
	case resp, ok := <-p.respCh:
		if !ok {
			return nil, errors.New("mux connection closed while awaiting DAP response")
		}
		return resp, nil
	case <-ctx.Done():
		p.Cancel()
		return nil, ctx.Err()
	}
}

// Cancel unregisters the pending sequence slot if the caller stops waiting.
func (p *PendingDAP) Cancel() {
	p.client.pendingMu.Lock()
	delete(p.client.pending, p.seq)
	p.client.pendingMu.Unlock()
}

// InFlight returns the number of currently registered pending DAP requests.
func (c *Client) InFlight() int {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	return len(c.pending)
}

// StartDAP transmits one CMSIS-DAP command frame without waiting for its response.
func (c *Client) StartDAP(ctx context.Context, cmd []byte) (*PendingDAP, error) {
	ps, err := c.StartDAPBatch(ctx, [][]byte{cmd})
	if err != nil {
		return nil, err
	}
	return ps[0], nil
}

// StartDAPBatch registers and writes one or more CMSIS-DAP frames in strict order
// using a single contiguous stream write so pipelined bursts coalesce cleanly.
func (c *Client) StartDAPBatch(ctx context.Context, cmds [][]byte) ([]*PendingDAP, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(cmds) == 0 {
		return nil, nil
	}
	totalBytes := 0
	for _, cmd := range cmds {
		if len(cmd) == 0 {
			return nil, errors.New("empty DAP command")
		}
		if len(cmd) > MaxFramePayload {
			return nil, fmt.Errorf("mux frame payload too large: %d > %d", len(cmd), MaxFramePayload)
		}
		totalBytes += HeaderSize + len(cmd)
	}

	pendings := make([]*PendingDAP, len(cmds))
	c.pendingMu.Lock()
	select {
	case <-c.closedCh:
		c.pendingMu.Unlock()
		return nil, errors.New("mux connection closed")
	default:
	}
	if len(c.pending)+len(cmds) > 255 {
		c.pendingMu.Unlock()
		return nil, errors.New("too many in-flight DAP commands")
	}
	for i := range cmds {
		var seq uint8
		found := false
		for attempts := 0; attempts < 256; attempts++ {
			cand := uint8(c.nextSeq.Add(1) & 0xFF)
			if _, exists := c.pending[cand]; cand != 0 && !exists {
				seq = cand
				found = true
				break
			}
		}
		if !found {
			for j := 0; j < i; j++ {
				delete(c.pending, pendings[j].seq)
			}
			c.pendingMu.Unlock()
			return nil, errors.New("no free DAP sequence slot")
		}
		respCh := make(chan []byte, 1)
		c.pending[seq] = respCh
		pendings[i] = &PendingDAP{client: c, seq: seq, respCh: respCh}
	}
	c.pendingMu.Unlock()

	buf := make([]byte, totalBytes)
	off := 0
	for i, cmd := range cmds {
		buf[off] = Magic0
		buf[off+1] = Magic1
		buf[off+2] = ChDAP
		buf[off+3] = pendings[i].seq
		binary.LittleEndian.PutUint16(buf[off+4:off+6], uint16(len(cmd)))
		copy(buf[off+HeaderSize:], cmd)
		off += HeaderSize + len(cmd)
	}

	if err := c.write(ctx, buf); err != nil {
		c.pendingMu.Lock()
		for _, p := range pendings {
			delete(c.pending, p.seq)
		}
		c.pendingMu.Unlock()
		return nil, err
	}
	return pendings, nil
}

// Abort uses reserved sequence zero so legacy probes' unsolicited replies
// cannot complete another command, even after sequence wraparound.
func (c *Client) Abort(ctx context.Context) error {
	return c.writeFrame(ctx, ChDAP, 0, []byte{0x07})
}

// ExecDAP sends one CMSIS-DAP command and waits for its matching response.
func (c *Client) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	p, err := c.StartDAP(ctx, cmd)
	if err != nil {
		return nil, err
	}
	return p.Wait(ctx)
}

// WriteUART sends bytes to the target MCU UART via the ESP32 bridge.
func (c *Client) WriteUART(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	for len(data) > 0 {
		chunk := data
		if len(chunk) > 256 {
			chunk = data[:256]
		}
		if err := c.writeFrame(context.Background(), ChUARTData, 0, chunk); err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

// SetUARTLineCoding sends USB CDC line coding (7 bytes: baud LE32, stopBits, parity, dataBits).
func (c *Client) SetUARTLineCoding(baud uint32, stopBits, parity, dataBits uint8) error {
	payload := make([]byte, 7)
	binary.LittleEndian.PutUint32(payload[0:4], baud)
	payload[4] = stopBits
	payload[5] = parity
	payload[6] = dataBits
	return c.writeFrame(context.Background(), ChUARTCtrl, 0, payload)
}

// UARTReceiveChannel returns incoming target UART data chunks.
func (c *Client) UARTReceiveChannel() <-chan []byte {
	return c.uartRxCh
}
