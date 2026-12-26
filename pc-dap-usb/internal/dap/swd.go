package dap

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// CMSIS-DAP Transfer request bits
	ReqDP         uint8 = 0x00
	ReqAP         uint8 = 1 << 0
	ReqWrite      uint8 = 0x00
	ReqRead       uint8 = 1 << 1
	ReqMatchValue uint8 = 1 << 4
	ReqMatchMask  uint8 = 1 << 5

	// DP register addresses
	DPIDR      uint8 = 0x00
	DPCtrlStat uint8 = 0x04
	DPSelect   uint8 = 0x08

	// AP register addresses (Bank 0)
	APCSW uint8 = 0x00
	APTAR uint8 = 0x04
	APDRW uint8 = 0x0C

	// AHB-AP CSW modes (DbgSwEnable | MasterType=Debug | HPROT)
	CSWBase          uint32 = 0x23000000
	CSWSize8         uint32 = 0x00000000
	CSWSize16        uint32 = 0x00000001
	CSWSize32        uint32 = 0x00000002
	CSWAddrIncOff    uint32 = 0x00000000
	CSWAddrIncSingle uint32 = 0x00000010

	// Cortex-M Core Debug registers
	RegCPUID uint32 = 0xE000ED00
	RegAIRCR uint32 = 0xE000ED0C
	RegDHCSR uint32 = 0xE000EDF0
	RegDCRSR uint32 = 0xE000EDF4
	RegDCRDR uint32 = 0xE000EDF8
	RegDEMCR uint32 = 0xE000EDFC

	DHCSRKey      uint32 = 0xA05F0000
	DHCSRCDebugEn uint32 = 1 << 0
	DHCSRCHalt    uint32 = 1 << 1
	DHCSRSRegRdy  uint32 = 1 << 16
	DHCSRSHalt    uint32 = 1 << 17

	DEMCRVCCoreReset uint32 = 1 << 0
	AIRCRVectKey     uint32 = 0x05FA0000
	AIRCRSysResetReq uint32 = 1 << 2
)

// SWDError represents a SWD bus ACK fault, WAIT timeout, or MatchValue mismatch.
type SWDError struct {
	Op        string
	Status    uint8
	Completed int
}

func (e *SWDError) Error() string {
	switch {
	case e.Status == 0x02:
		return fmt.Sprintf("SWD %s: 目标忙超时 (ACK WAIT)", e.Op)
	case e.Status == 0x04:
		if strings.Contains(strings.ToUpper(e.Op), "0XE000") {
			return fmt.Sprintf("SWD %s: 调试总线访问异常 (ACK FAULT，SWD 信号受瞬态干扰或目标内核已复位)", e.Op)
		}
		return fmt.Sprintf("SWD %s: 总线访问故障 (ACK FAULT，目标地址不可访问或芯片已开启读保护)", e.Op)
	case (e.Status & 0x10) != 0:
		return fmt.Sprintf("SWD %s: 寄存器匹配等待未就绪 (status=0x%02x)", e.Op, e.Status)
	default:
		return fmt.Sprintf("SWD %s: 传输失败 (status=0x%02x)", e.Op, e.Status)
	}
}

// IsFault reports whether err was caused by a SWD ACK FAULT (e.g. reading Flash under RDP Level 1).
func IsFault(err error) bool {
	var se *SWDError
	return errors.As(err, &se) && se.Status == 0x04
}

func isMatchMismatch(err error) bool {
	var se *SWDError
	return errors.As(err, &se) && (se.Status&0x10) != 0 && (se.Status&0x06) == 0
}

func isTransientSWDError(err error) bool {
	var se *SWDError
	return errors.As(err, &se) && (se.Status == 0x02 || se.Status == 0x04 || se.Status == 0x08 || se.Status == 0xFF)
}

func isRetryableDebugOrRAMAddr(addr uint32) bool {
	return (addr >= 0xE000E000 && addr < 0xE000F000) ||
		(addr >= 0x20000000 && addr < 0x20200000) ||
		(addr >= 0x10000000 && addr < 0x10020000)
}

// retryLink runs op again after transient link errors. Over Wi-Fi the probe sees
// interference in bursts of up to about a second, so retries back off to outlast one.
// A target that has not answered any memory access is more likely locked than noisy,
// so it only gets two immediate retries.
func (c *Client) retryLink(ctx context.Context, err error, op func() error) error {
	for i := 0; i < 5 && isTransientSWDError(err) && ctx.Err() == nil; i++ {
		if c.memOK {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(50 * time.Millisecond << i):
			}
		} else if i >= 2 {
			break
		}
		c.recoverSWDBus(ctx)
		err = op()
	}
	if err == nil {
		c.memOK = true
	}
	return err
}

// Client provides high-level Cortex-M SWD & AHB-AP memory/register operations over any Transport.
type Client struct {
	tr              Transport
	dpidr           uint32
	lastSelect      uint32
	hasSelect       bool
	lastCSW         uint32
	hasCSW          bool
	noMatchTransfer bool
	memOK           bool
}

func NewClient(tr Transport) *Client {
	return &Client{tr: tr}
}
func (c *Client) DPIDR() uint32 { return c.dpidr }

func (c *Client) invalidateCache() {
	c.hasSelect = false
	c.hasCSW = false
}

// ConnectSWD performs the full JTAG-to-SWD switch, clock setup, DP power-up, and AHB-AP initialization.
func (c *Client) ConnectSWD(ctx context.Context, clockHz uint32) (uint32, error) {
	c.invalidateCache()
	c.memOK = false
	if clockHz == 0 {
		clockHz = 2_000_000
	}

	// 1. DAP_Connect(SWD)
	resp, err := c.tr.ExecDAP(ctx, []byte{CmdConnect, PortSWD})
	if err != nil {
		return 0, fmt.Errorf("DAP_Connect 失败: %w", err)
	}
	if len(resp) < 2 || resp[0] != CmdConnect || resp[1] != PortSWD {
		return 0, errors.New("探针拒绝开启 SWD 端口")
	}

	// 2. DAP_SWJ_Clock
	var clkCmd [5]byte
	clkCmd[0] = CmdSWJClock
	binary.LittleEndian.PutUint32(clkCmd[1:5], clockHz)
	if resp, err = c.tr.ExecDAP(ctx, clkCmd[:]); err != nil || len(resp) < 2 || resp[1] != 0 {
		return 0, fmt.Errorf("设置 SWD 时钟 (%d Hz) 失败", clockHz)
	}

	// 3. DAP_TransferConfigure (idle=0, waitRetry=500, matchRetry=128) & DAP_SWD_Configure (turnaround=1)
	var tcCmd [6]byte
	tcCmd[0] = CmdTransferConfigure
	tcCmd[1] = 0
	binary.LittleEndian.PutUint16(tcCmd[2:4], 500)
	binary.LittleEndian.PutUint16(tcCmd[4:6], 128)
	_, _ = c.tr.ExecDAP(ctx, tcCmd[:])
	_, _ = c.tr.ExecDAP(ctx, []byte{CmdSWDConfigure, 0x00})

	// 4. Standard ARM JTAG-to-SWD line reset sequence:
	// >=50 ones (64), 0xE79E (16-bit LSB-first: 0x9E, 0xE7), >=50 ones (64), 8 zeros idle.
	seq := []byte{
		CmdSWJSequence, 152,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0x9E, 0xE7,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0x00,
	}
	if _, err := c.tr.ExecDAP(ctx, seq); err != nil {
		return 0, fmt.Errorf("SWJ_Sequence 失败: %w", err)
	}

	// 5. Read DPIDR (mandatory first read after line reset)
	dpidr, err := c.ReadDP(ctx, DPIDR)
	if err != nil {
		// Retry once with hardware nRESET released high in case nRST was held low.
		_ = c.SetNRST(ctx, true, 10000)
		_, _ = c.tr.ExecDAP(ctx, seq)
		dpidr, err = c.ReadDP(ctx, DPIDR)
		if err != nil {
			return 0, fmt.Errorf("未检测到目标芯片 SWD 应答（请检查 SWCLK/SWDIO/GND 接线与目标供电）: %w", err)
		}
	}
	c.dpidr = dpidr

	// 6. Clear sticky errors via ABORT
	_ = c.WriteAbort(ctx, 0x1E)

	// 7. Power up debug & system domains: CSYSPWRUPREQ | CDBGPWRUPREQ = 0x50000000
	if err := c.WriteDP(ctx, DPCtrlStat, 0x50000000); err != nil {
		return 0, fmt.Errorf("唤醒目标调试电源域失败: %w", err)
	}
	deadline := time.Now().Add(300 * time.Millisecond)
	var lastStat uint32
	poweredUp := false
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		st, rerr := c.ReadDP(ctx, DPCtrlStat)
		if rerr == nil {
			lastStat = st
			if (st & 0xA0000000) == 0xA0000000 {
				poweredUp = true
				break
			}
		}
		time.Sleep(3 * time.Millisecond)
	}
	if !poweredUp {
		return 0, fmt.Errorf("目标调试电源域上电超时 (DP CTRL/STAT=0x%08X，请检查目标供电与复位引脚)", lastStat)
	}

	// 8. Select AP 0, Bank 0
	if err := c.ensureSelect(ctx, 0x00000000); err != nil {
		return 0, err
	}
	return dpidr, nil
}

// Disconnect releases the SWD debug port cleanly.
func (c *Client) Disconnect(ctx context.Context) error {
	c.invalidateCache()
	_, err := c.tr.ExecDAP(ctx, []byte{CmdDisconnect})
	return err
}

// WriteAbort clears SWD sticky error flags via DAP_WriteABORT.
func (c *Client) WriteAbort(ctx context.Context, flags uint32) error {
	c.invalidateCache()
	var cmd [6]byte
	cmd[0] = CmdWriteAbort
	cmd[1] = 0
	binary.LittleEndian.PutUint32(cmd[2:6], flags)
	resp, err := c.tr.ExecDAP(ctx, cmd[:])
	if err != nil {
		return err
	}
	if len(resp) < 2 || resp[0] != CmdWriteAbort || resp[1] != 0 {
		return errors.New("DAP_WriteABORT failed")
	}
	return nil
}

// ClearStickyErrors clears DP sticky error bits after a faulted transfer.
func (c *Client) ClearStickyErrors(ctx context.Context) {
	_ = c.WriteAbort(ctx, 0x1E)
}

// recoverSWDBus clears DP sticky errors and, if the SWD wire lost bit framing or debug power
// domain ack after a transient RF/clock glitch, re-synchronizes the SWD DP without resetting the CPU/SRAM.
func (c *Client) recoverSWDBus(ctx context.Context) {
	c.invalidateCache()
	if ctx.Err() != nil {
		return
	}
	if err := c.WriteAbort(ctx, 0x1E); err == nil {
		if vals, rerr := c.execTransfer(ctx, "ReadDPCtrlStat", []xferOp{{req: ReqDP | ReqRead | dpAddrBits(DPCtrlStat)}}); rerr == nil && len(vals) == 1 {
			if (vals[0] & 0xA0000000) == 0xA0000000 {
				return
			}
			_ = c.WriteDP(ctx, DPCtrlStat, 0x50000000)
			return
		}
	}
	seq := []byte{
		CmdSWJSequence, 152,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0x9E, 0xE7,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0x00,
	}
	_, _ = c.tr.ExecDAP(ctx, seq)
	_, _ = c.execTransfer(ctx, "ResyncDPIDR", []xferOp{{req: ReqDP | ReqRead | dpAddrBits(DPIDR)}})
	_ = c.WriteAbort(ctx, 0x1E)
	_ = c.WriteDP(ctx, DPCtrlStat, 0x50000000)
	c.invalidateCache()
}

// SetNRST drives the hardware nRESET pin (bit 7) via DAP_SWJ_Pins.
func (c *Client) SetNRST(ctx context.Context, high bool, waitUs uint32) error {
	var cmd [7]byte
	cmd[0] = CmdSWJPins
	if high {
		cmd[1] = 1 << 7
	}
	cmd[2] = 1 << 7 // select nRESET
	binary.LittleEndian.PutUint32(cmd[3:7], waitUs)
	_, err := c.tr.ExecDAP(ctx, cmd[:])
	return err
}

type xferOp struct {
	req uint8
	val uint32
}

func (c *Client) execTransfer(ctx context.Context, opName string, ops []xferOp) ([]uint32, error) {
	if len(ops) == 0 {
		return nil, nil
	}
	buf := make([]byte, 3, 3+len(ops)*5)
	buf[0] = CmdTransfer
	buf[1] = 0
	buf[2] = uint8(len(ops))
	readCount := 0
	for _, op := range ops {
		buf = append(buf, op.req)
		hasVal := (op.req&ReqRead) == 0 || (op.req&(ReqMatchValue|ReqMatchMask)) != 0
		if hasVal {
			var v [4]byte
			binary.LittleEndian.PutUint32(v[:], op.val)
			buf = append(buf, v[:]...)
		} else {
			readCount++
		}
	}
	resp, err := c.tr.ExecDAP(ctx, buf)
	if err != nil {
		c.invalidateCache()
		return nil, err
	}
	if len(resp) < 3 || resp[0] != CmdTransfer {
		c.invalidateCache()
		return nil, fmt.Errorf("unexpected DAP_Transfer response for %s", opName)
	}
	completed := int(resp[1])
	status := resp[2]
	if status != 0x01 || completed != len(ops) {
		c.invalidateCache()
		return nil, &SWDError{Op: opName, Status: status, Completed: completed}
	}
	if len(resp) < 3+readCount*4 {
		c.invalidateCache()
		return nil, fmt.Errorf("short DAP_Transfer read payload for %s", opName)
	}
	out := make([]uint32, readCount)
	for i := 0; i < readCount; i++ {
		out[i] = binary.LittleEndian.Uint32(resp[3+i*4 : 7+i*4])
	}
	return out, nil
}

func dpAddrBits(addr uint8) uint8 { return addr & 0x0C }

func (c *Client) ReadDP(ctx context.Context, addr uint8) (uint32, error) {
	vals, err := c.execTransfer(ctx, "ReadDP", []xferOp{{req: ReqDP | ReqRead | dpAddrBits(addr)}})
	if err != nil {
		return 0, err
	}
	return vals[0], nil
}

func (c *Client) WriteDP(ctx context.Context, addr uint8, val uint32) error {
	_, err := c.execTransfer(ctx, "WriteDP", []xferOp{{req: ReqDP | ReqWrite | dpAddrBits(addr), val: val}})
	if err == nil && addr == DPSelect {
		c.lastSelect = val
		c.hasSelect = true
	}
	return err
}

func (c *Client) ensureSelect(ctx context.Context, sel uint32) error {
	if c.hasSelect && c.lastSelect == sel {
		return nil
	}
	return c.WriteDP(ctx, DPSelect, sel)
}

func (c *Client) ensureCSW(ctx context.Context, csw uint32) error {
	if err := c.ensureSelect(ctx, 0x00000000); err != nil {
		return err
	}
	if c.hasCSW && c.lastCSW == csw {
		return nil
	}
	_, err := c.execTransfer(ctx, "WriteCSW", []xferOp{{req: ReqAP | ReqWrite | APCSW, val: csw}})
	if err == nil {
		c.lastCSW = csw
		c.hasCSW = true
	}
	return err
}

// ReadAP reads a register of the given access port. Memory accessors re-select AP 0 on their own.
func (c *Client) ReadAP(ctx context.Context, ap, reg uint8) (uint32, error) {
	if err := c.ensureSelect(ctx, uint32(ap)<<24|uint32(reg&0xF0)); err != nil {
		return 0, err
	}
	vals, err := c.execTransfer(ctx, fmt.Sprintf("ReadAP(%d, 0x%02X)", ap, reg), []xferOp{{req: ReqAP | ReqRead | (reg & 0x0C)}})
	if err != nil {
		return 0, err
	}
	return vals[0], nil
}

// WriteAP writes a register of the given access port.
func (c *Client) WriteAP(ctx context.Context, ap, reg uint8, val uint32) error {
	if err := c.ensureSelect(ctx, uint32(ap)<<24|uint32(reg&0xF0)); err != nil {
		return err
	}
	_, err := c.execTransfer(ctx, fmt.Sprintf("WriteAP(%d, 0x%02X)", ap, reg), []xferOp{{req: ReqAP | ReqWrite | (reg & 0x0C), val: val}})
	return err
}

func (c *Client) readMem32Once(ctx context.Context, addr uint32) (uint32, error) {
	var ops []xferOp
	if !c.hasSelect || c.lastSelect != 0 {
		ops = append(ops, xferOp{req: ReqDP | ReqWrite | DPSelect, val: 0})
	}
	wantCSW := CSWBase | CSWSize32 | CSWAddrIncOff
	if !c.hasCSW || c.lastCSW != wantCSW {
		ops = append(ops, xferOp{req: ReqAP | ReqWrite | APCSW, val: wantCSW})
	}
	ops = append(ops,
		xferOp{req: ReqAP | ReqWrite | APTAR, val: addr},
		xferOp{req: ReqAP | ReqRead | APDRW},
	)
	vals, err := c.execTransfer(ctx, fmt.Sprintf("ReadMem32(0x%08X)", addr), ops)
	if err != nil {
		return 0, err
	}
	c.lastSelect, c.hasSelect = 0, true
	c.lastCSW, c.hasCSW = wantCSW, true
	return vals[0], nil
}

// ReadMem32 reads a single 32-bit word from target address space, automatically recovering
// from transient SWD glitches on Cortex-M debug registers and SRAM.
func (c *Client) ReadMem32(ctx context.Context, addr uint32) (uint32, error) {
	val, err := c.readMem32Once(ctx, addr)
	c.memOK = c.memOK || err == nil
	if err == nil || !isRetryableDebugOrRAMAddr(addr) {
		return val, err
	}
	err = c.retryLink(ctx, err, func() (e error) {
		val, e = c.readMem32Once(ctx, addr)
		return e
	})
	if err != nil {
		return 0, err
	}
	return val, nil
}

func (c *Client) writeMem32Once(ctx context.Context, addr, val uint32) error {
	var ops []xferOp
	if !c.hasSelect || c.lastSelect != 0 {
		ops = append(ops, xferOp{req: ReqDP | ReqWrite | DPSelect, val: 0})
	}
	wantCSW := CSWBase | CSWSize32 | CSWAddrIncOff
	if !c.hasCSW || c.lastCSW != wantCSW {
		ops = append(ops, xferOp{req: ReqAP | ReqWrite | APCSW, val: wantCSW})
	}
	ops = append(ops,
		xferOp{req: ReqAP | ReqWrite | APTAR, val: addr},
		xferOp{req: ReqAP | ReqWrite | APDRW, val: val},
	)
	if _, err := c.execTransfer(ctx, fmt.Sprintf("WriteMem32(0x%08X)", addr), ops); err != nil {
		return err
	}
	c.lastSelect, c.hasSelect = 0, true
	c.lastCSW, c.hasCSW = wantCSW, true
	return nil
}

// WriteMem32 writes a single 32-bit word to target address space, automatically recovering
// from transient SWD glitches on Cortex-M debug registers and SRAM.
func (c *Client) WriteMem32(ctx context.Context, addr, val uint32) error {
	err := c.writeMem32Once(ctx, addr, val)
	c.memOK = c.memOK || err == nil
	if err == nil || !isRetryableDebugOrRAMAddr(addr) {
		return err
	}
	// A lost reply does not prove the target missed a reset, resume or step.
	if addr == RegAIRCR || (addr == RegDHCSR && val&0x06 != DHCSRCHalt) {
		return err
	}
	return c.retryLink(ctx, err, func() error { return c.writeMem32Once(ctx, addr, val) })
}

// ReadMem16 reads an aligned 16-bit halfword using AHB-AP byte-lane rules.
func (c *Client) ReadMem16(ctx context.Context, addr uint32) (uint16, error) {
	if err := c.ensureCSW(ctx, CSWBase|CSWSize16|CSWAddrIncOff); err != nil {
		return 0, err
	}
	vals, err := c.execTransfer(ctx, fmt.Sprintf("ReadMem16(0x%08X)", addr), []xferOp{
		{req: ReqAP | ReqWrite | APTAR, val: addr},
		{req: ReqAP | ReqRead | APDRW},
	})
	if err != nil {
		return 0, err
	}
	shift := (addr & 0x02) * 8
	return uint16((vals[0] >> shift) & 0xFFFF), nil
}

// WriteMem16 writes an aligned 16-bit halfword (essential for STM32F1/F0/GD32 Option Bytes at 0x1FFFF800).
func (c *Client) WriteMem16(ctx context.Context, addr uint32, val uint16) error {
	if err := c.ensureCSW(ctx, CSWBase|CSWSize16|CSWAddrIncOff); err != nil {
		return err
	}
	laneReplicated := uint32(val) | (uint32(val) << 16)
	_, err := c.execTransfer(ctx, fmt.Sprintf("WriteMem16(0x%08X)", addr), []xferOp{
		{req: ReqAP | ReqWrite | APTAR, val: addr},
		{req: ReqAP | ReqWrite | APDRW, val: laneReplicated},
	})
	return err
}

// ReadMem8 reads a single byte using AHB-AP byte-lane rules.
func (c *Client) ReadMem8(ctx context.Context, addr uint32) (uint8, error) {
	if err := c.ensureCSW(ctx, CSWBase|CSWSize8|CSWAddrIncOff); err != nil {
		return 0, err
	}
	vals, err := c.execTransfer(ctx, fmt.Sprintf("ReadMem8(0x%08X)", addr), []xferOp{
		{req: ReqAP | ReqWrite | APTAR, val: addr},
		{req: ReqAP | ReqRead | APDRW},
	})
	if err != nil {
		return 0, err
	}
	shift := (addr & 0x03) * 8
	return uint8((vals[0] >> shift) & 0xFF), nil
}

// maxWordsPerBlock computes the maximum words fitting in one packet (either standalone
// DAP_TransferBlock or 0x7F batched [CmdTransfer(TAR) + CmdTransferBlock]).
func (c *Client) maxWordsPerBlock(withBatchedTAR bool, isRead bool) int {
	pktSz := c.tr.PacketSize()
	if pktSz < 64 {
		pktSz = 64
	}
	overheadReq := 5
	overheadResp := 4
	if withBatchedTAR {
		// 0x7F header (2B) + CmdTransfer(1 write TAR = 8B req, 3B resp) + CmdTransferBlock (5B req, 4B resp)
		overheadReq = 2 + 8 + 5
		overheadResp = 2 + 3 + 4
	}
	var maxWords int
	if isRead {
		maxWords = (pktSz - overheadResp) / 4
	} else {
		maxWords = (pktSz - overheadReq) / 4
	}
	if maxWords < 1 {
		maxWords = 1
	}
	if maxWords > 256 {
		maxWords = 256 // 1 KiB AHB-AP TAR auto-increment ceiling
	}
	return maxWords
}

func encodeBatchedTARAndWriteBlock(addr uint32, words []uint32) []byte {
	// 0x7F [count=2] [CmdTransfer(0, 1, AP|W|TAR, addr)] [CmdTransferBlock(0, len, AP|W|DRW, words...)]
	buf := make([]byte, 2+8+5+len(words)*4)
	buf[0] = CmdExecuteCommands
	buf[1] = 2
	// Cmd 1: DAP_Transfer (write TAR)
	buf[2] = CmdTransfer
	buf[3] = 0
	buf[4] = 1
	buf[5] = ReqAP | ReqWrite | APTAR
	binary.LittleEndian.PutUint32(buf[6:10], addr)
	// Cmd 2: DAP_TransferBlock (write DRW)
	buf[10] = CmdTransferBlock
	buf[11] = 0
	binary.LittleEndian.PutUint16(buf[12:14], uint16(len(words)))
	buf[14] = ReqAP | ReqWrite | APDRW
	for i, w := range words {
		binary.LittleEndian.PutUint32(buf[15+i*4:19+i*4], w)
	}
	return buf
}

func encodeBatchedTARAndReadBlock(addr uint32, wordCount int) []byte {
	buf := make([]byte, 2+8+5)
	buf[0] = CmdExecuteCommands
	buf[1] = 2
	buf[2] = CmdTransfer
	buf[3] = 0
	buf[4] = 1
	buf[5] = ReqAP | ReqWrite | APTAR
	binary.LittleEndian.PutUint32(buf[6:10], addr)
	buf[10] = CmdTransferBlock
	buf[11] = 0
	binary.LittleEndian.PutUint16(buf[12:14], uint16(wordCount))
	buf[14] = ReqAP | ReqRead | APDRW
	return buf
}

// WriteMemBlock writes arbitrary bytes (32-bit aligned base address; pads tail with padByte if needed)
// using high-throughput DAP_TransferBlock + 0x7F batching + optional network/WinUSB pipelining, strictly
// splitting at 1 KiB (0x400) AHB-AP TAR boundaries.
func (c *Client) WriteMemBlock(ctx context.Context, baseAddr uint32, data []byte, padByte byte) error {
	err := c.writeMemBlockOnce(ctx, baseAddr, data, padByte)
	c.memOK = c.memOK || err == nil
	if err == nil || !isRetryableDebugOrRAMAddr(baseAddr) {
		return err
	}
	// Writing RAM again is harmless.
	return c.retryLink(ctx, err, func() error { return c.writeMemBlockOnce(ctx, baseAddr, data, padByte) })
}

func (c *Client) writeMemBlockOnce(ctx context.Context, baseAddr uint32, data []byte, padByte byte) error {
	if len(data) == 0 {
		return nil
	}
	if baseAddr&0x3 != 0 {
		return fmt.Errorf("WriteMemBlock requires 4-byte aligned base address, got 0x%08X", baseAddr)
	}
	if err := c.ensureCSW(ctx, CSWBase|CSWSize32|CSWAddrIncSingle); err != nil {
		return err
	}

	wordTotal := (len(data) + 3) / 4
	words := make([]uint32, wordTotal)
	for i := 0; i < wordTotal; i++ {
		var b [4]byte
		b[0], b[1], b[2], b[3] = padByte, padByte, padByte, padByte
		copy(b[:], data[i*4:])
		words[i] = binary.LittleEndian.Uint32(b[:])
	}

	maxW := c.maxWordsPerBlock(true, false)
	var cmds [][]byte
	var expectCounts []int
	curAddr := baseAddr
	idx := 0
	for idx < len(words) {
		// Respect 1 KiB (0x400) AHB-AP TAR auto-increment boundary!
		remIn1K := int((0x400 - (curAddr & 0x3FF)) / 4)
		chunkW := len(words) - idx
		if chunkW > maxW {
			chunkW = maxW
		}
		if chunkW > remIn1K {
			chunkW = remIn1K
		}
		cmds = append(cmds, encodeBatchedTARAndWriteBlock(curAddr, words[idx:idx+chunkW]))
		expectCounts = append(expectCounts, chunkW)
		curAddr += uint32(chunkW * 4)
		idx += chunkW
	}

	checkResp := func(resp []byte, wantWords int) error {
		// Expect: [0x7F, 2, CmdTransfer, 1, 0x01, CmdTransferBlock, cntLo, cntHi, 0x01] = 9 bytes
		if len(resp) < 9 || resp[0] != CmdExecuteCommands || resp[1] != 2 {
			// Fallback check if probe does not support 0x7F
			return errors.New("unexpected 0x7F batch write response")
		}
		if resp[2] != CmdTransfer || resp[3] != 1 || resp[4] != 0x01 {
			return &SWDError{Op: "WriteMemBlock(TAR)", Status: resp[4]}
		}
		gotW := int(binary.LittleEndian.Uint16(resp[6:8]))
		if resp[5] != CmdTransferBlock || resp[8] != 0x01 || gotW != wantWords {
			return &SWDError{Op: "WriteMemBlock(DRW)", Status: resp[8]}
		}
		return nil
	}

	if bt, ok := c.tr.(BatchTransport); ok && c.tr.PacketCount() > 1 && len(cmds) > 1 {
		resps, err := bt.ExecDAPBatch(ctx, cmds)
		if err != nil {
			c.invalidateCache()
			return err
		}
		for i, r := range resps {
			if err := checkResp(r, expectCounts[i]); err != nil {
				c.invalidateCache()
				return err
			}
		}
		return nil
	}

	for i, cmd := range cmds {
		resp, err := c.tr.ExecDAP(ctx, cmd)
		if err != nil {
			c.invalidateCache()
			return err
		}
		if err := checkResp(resp, expectCounts[i]); err != nil {
			// Fallback for legacy third-party CMSIS-DAP v1 probes without 0x7F support
			if i == 0 && len(resp) > 0 && resp[0] != CmdExecuteCommands {
				return c.writeMemBlockFallbackNo7F(ctx, baseAddr, words)
			}
			c.invalidateCache()
			return err
		}
	}
	return nil
}

func (c *Client) writeMemBlockFallbackNo7F(ctx context.Context, baseAddr uint32, words []uint32) error {
	maxW := c.maxWordsPerBlock(false, false)
	curAddr := baseAddr
	for idx := 0; idx < len(words); {
		remIn1K := int((0x400 - (curAddr & 0x3FF)) / 4)
		chunkW := len(words) - idx
		if chunkW > maxW {
			chunkW = maxW
		}
		if chunkW > remIn1K {
			chunkW = remIn1K
		}
		if _, err := c.execTransfer(ctx, "WriteTAR", []xferOp{{req: ReqAP | ReqWrite | APTAR, val: curAddr}}); err != nil {
			return err
		}
		blk := make([]byte, 5+chunkW*4)
		blk[0] = CmdTransferBlock
		blk[1] = 0
		binary.LittleEndian.PutUint16(blk[2:4], uint16(chunkW))
		blk[4] = ReqAP | ReqWrite | APDRW
		for j := 0; j < chunkW; j++ {
			binary.LittleEndian.PutUint32(blk[5+j*4:9+j*4], words[idx+j])
		}
		resp, err := c.tr.ExecDAP(ctx, blk)
		if err != nil {
			return err
		}
		if len(resp) < 4 || resp[0] != CmdTransferBlock || resp[3] != 0x01 || int(binary.LittleEndian.Uint16(resp[1:3])) != chunkW {
			status := uint8(0xFF)
			if len(resp) >= 4 {
				status = resp[3]
			}
			return &SWDError{Op: "TransferBlockWrite", Status: status}
		}
		curAddr += uint32(chunkW * 4)
		idx += chunkW
	}
	return nil
}

// ReadMemBlock reads `size` bytes starting at 4-byte aligned `baseAddr`.
func (c *Client) ReadMemBlock(ctx context.Context, baseAddr uint32, size int) ([]byte, error) {
	if size <= 0 {
		return nil, nil
	}
	if baseAddr&0x3 != 0 {
		return nil, fmt.Errorf("ReadMemBlock requires 4-byte aligned base address, got 0x%08X", baseAddr)
	}
	if err := c.ensureCSW(ctx, CSWBase|CSWSize32|CSWAddrIncSingle); err != nil {
		return nil, err
	}

	totalWords := (size + 3) / 4
	maxW := c.maxWordsPerBlock(true, true)
	var cmds [][]byte
	var expectCounts []int
	curAddr := baseAddr
	for rem := totalWords; rem > 0; {
		remIn1K := int((0x400 - (curAddr & 0x3FF)) / 4)
		chunkW := rem
		if chunkW > maxW {
			chunkW = maxW
		}
		if chunkW > remIn1K {
			chunkW = remIn1K
		}
		cmds = append(cmds, encodeBatchedTARAndReadBlock(curAddr, chunkW))
		expectCounts = append(expectCounts, chunkW)
		curAddr += uint32(chunkW * 4)
		rem -= chunkW
	}

	out := make([]byte, totalWords*4)
	parseChunk := func(resp []byte, wantWords int) ([]byte, error) {
		// Check 0x7F header and sub-command status bytes BEFORE checking full read payload length,
		// because an aborted/parity-faulted DAP_TransferBlock returns only `9 + completedWords*4` bytes!
		if len(resp) < 5 || resp[0] != CmdExecuteCommands {
			return nil, fmt.Errorf("unexpected 0x7F batch read response (len=%d)", len(resp))
		}
		if resp[2] != CmdTransfer {
			return nil, fmt.Errorf("unexpected 0x7F TAR sub-response 0x%02x", resp[2])
		}
		if resp[4] != 0x01 || resp[3] != 1 {
			return nil, &SWDError{Op: "ReadMemBlock(TAR)", Status: resp[4], Completed: int(resp[3])}
		}
		if len(resp) < 9 || resp[1] != 2 || resp[5] != CmdTransferBlock {
			return nil, fmt.Errorf("unexpected 0x7F block sub-response (len=%d, cnt=%d)", len(resp), resp[1])
		}
		gotW := int(binary.LittleEndian.Uint16(resp[6:8]))
		if resp[8] != 0x01 || gotW != wantWords {
			return nil, &SWDError{Op: "ReadMemBlock(DRW)", Status: resp[8], Completed: gotW}
		}
		need := 9 + wantWords*4
		if len(resp) < need {
			return nil, fmt.Errorf("short 0x7F batch read payload (got %dB, want %dB)", len(resp), need)
		}
		return resp[9 : 9+wantWords*4], nil
	}

	retrySingleChunk := func(cmd []byte, wantWords int, first error) ([]byte, error) {
		var payload []byte
		err := c.retryLink(ctx, first, func() error {
			if err := c.ensureCSW(ctx, CSWBase|CSWSize32|CSWAddrIncSingle); err != nil {
				return err
			}
			r, err := c.tr.ExecDAP(ctx, cmd)
			if err != nil {
				return err
			}
			payload, err = parseChunk(r, wantWords)
			return err
		})
		return payload, err
	}
	if bt, ok := c.tr.(BatchTransport); ok && c.tr.PacketCount() > 1 && len(cmds) > 1 {
		resps, err := bt.ExecDAPBatch(ctx, cmds)
		if err != nil {
			c.invalidateCache()
			return nil, err
		}
		outOff := 0
		for i, r := range resps {
			wantW := expectCounts[i]
			payload, perr := parseChunk(r, wantW)
			if perr != nil {
				if isTransientSWDError(perr) && ctx.Err() == nil {
					payload, perr = retrySingleChunk(cmds[i], wantW, perr)
				}
				if perr != nil {
					c.invalidateCache()
					return nil, perr
				}
			}
			copy(out[outOff:outOff+wantW*4], payload)
			outOff += wantW * 4
			c.memOK = true
		}
		return out[:size], nil
	}

	outOff := 0
	for i, cmd := range cmds {
		resp, err := c.tr.ExecDAP(ctx, cmd)
		if err != nil {
			c.invalidateCache()
			return nil, err
		}
		if i == 0 && len(resp) > 0 && resp[0] != CmdExecuteCommands {
			return c.readMemBlockFallbackNo7F(ctx, baseAddr, totalWords, size)
		}
		wantW := expectCounts[i]
		payload, perr := parseChunk(resp, wantW)
		if perr != nil {
			if isTransientSWDError(perr) && ctx.Err() == nil {
				payload, perr = retrySingleChunk(cmd, wantW, perr)
			}
			if perr != nil {
				c.invalidateCache()
				return nil, perr
			}
		}
		copy(out[outOff:outOff+wantW*4], payload)
		outOff += wantW * 4
		c.memOK = true
	}
	return out[:size], nil
}

func (c *Client) readMemBlockFallbackNo7F(ctx context.Context, baseAddr uint32, totalWords, size int) ([]byte, error) {
	maxW := c.maxWordsPerBlock(false, true)
	out := make([]byte, totalWords*4)
	outOff := 0
	curAddr := baseAddr
	for rem := totalWords; rem > 0; {
		remIn1K := int((0x400 - (curAddr & 0x3FF)) / 4)
		chunkW := rem
		if chunkW > maxW {
			chunkW = maxW
		}
		if chunkW > remIn1K {
			chunkW = remIn1K
		}
		if _, err := c.execTransfer(ctx, "WriteTAR", []xferOp{{req: ReqAP | ReqWrite | APTAR, val: curAddr}}); err != nil {
			return nil, err
		}
		var blk [5]byte
		blk[0] = CmdTransferBlock
		blk[1] = 0
		binary.LittleEndian.PutUint16(blk[2:4], uint16(chunkW))
		blk[4] = ReqAP | ReqRead | APDRW
		resp, err := c.tr.ExecDAP(ctx, blk[:])
		if err != nil {
			return nil, err
		}
		if len(resp) < 4+chunkW*4 || resp[0] != CmdTransferBlock || resp[3] != 0x01 {
			status := uint8(0xFF)
			if len(resp) >= 4 {
				status = resp[3]
			}
			return nil, &SWDError{Op: "TransferBlockRead", Status: status}
		}
		copy(out[outOff:outOff+chunkW*4], resp[4:4+chunkW*4])
		outOff += chunkW * 4
		curAddr += uint32(chunkW * 4)
		rem -= chunkW
	}
	return out[:size], nil
}

// Halt stops the Cortex-M core and waits for S_HALT.
func (c *Client) Halt(ctx context.Context) error {
	if err := c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn|DHCSRCHalt); err != nil {
		return err
	}
	deadline := time.Now().Add(2500 * time.Millisecond)
	var lastErr error
	for attempts := 0; attempts < 6 || time.Now().Before(deadline); attempts++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		val, err := c.ReadMem32(ctx, RegDHCSR)
		if err == nil && (val&DHCSRSHalt) != 0 {
			return nil
		}
		if err != nil {
			lastErr = err
		} else {
			_ = c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn|DHCSRCHalt)
		}
		time.Sleep(2 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("等待 Cortex-M 内核暂停 (S_HALT) 失败: %w", lastErr)
	}
	return errors.New("等待 Cortex-M 内核暂停 (S_HALT) 超时")
}

// ResetHalt performs a clean vector-catch reset-halt or halt+disable-interrupts so no user
// interrupt/timer can fire while running a RAM flash algorithm.
func (c *Client) ResetHalt(ctx context.Context) error {
	if err := c.Halt(ctx); err != nil {
		return err
	}
	// Enable vector catch on reset, then issue SYSRESETREQ.
	_ = c.WriteMem32(ctx, RegDEMCR, DEMCRVCCoreReset)
	_ = c.WriteMem32(ctx, RegAIRCR, AIRCRVectKey|AIRCRSysResetReq)
	time.Sleep(25 * time.Millisecond)
	c.ClearStickyErrors(ctx)
	if err := c.Halt(ctx); err != nil {
		return err
	}
	_ = c.WriteMem32(ctx, RegDEMCR, 0)
	// Ensure PRIMASK = 1 (bit 0 of special register 20: CONTROL/FAULTMASK/BASEPRI/PRIMASK)
	_ = c.WriteCoreReg(ctx, 20, 0x00000001)
	return nil
}

// ResetAndRun releases debug halt and triggers a system reset so user firmware starts running.
func (c *Client) ResetAndRun(ctx context.Context) error {
	_ = c.WriteMem32(ctx, RegDEMCR, 0)
	_ = c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn)
	_ = c.WriteMem32(ctx, RegAIRCR, AIRCRVectKey|AIRCRSysResetReq)
	// Also pulse hardware nRST briefly in case SYSRESETREQ is gated by Option Byte reload.
	_ = c.SetNRST(ctx, false, 5000)
	_ = c.SetNRST(ctx, true, 15000)
	return nil
}

// IsHalted reports whether the target Cortex-M core is currently halted (DHCSR.S_HALT).
func (c *Client) IsHalted(ctx context.Context) (bool, error) {
	dhcsr, err := c.ReadMem32(ctx, RegDHCSR)
	if err != nil {
		return false, err
	}
	return (dhcsr & DHCSRSHalt) != 0, nil
}

// PreserveRunState must be called before IdentifyTarget halts the core.
// Defer the returned function only for read-only operations, before disconnecting.
func (c *Client) PreserveRunState(ctx context.Context) func() {
	halted, err := c.IsHalted(ctx)
	if err != nil || halted {
		return func() {}
	}
	return func() {
		restore, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = c.Resume(restore)
	}
}

// Resume releases C_HALT so a halted Cortex-M target resumes running.
func (c *Client) Resume(ctx context.Context) error {
	return c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn)
}

// WriteCoreReg writes a Cortex-M core register (0..15, 16=xPSR, 20=PRIMASK/CONTROL).
func (c *Client) WriteCoreReg(ctx context.Context, reg uint8, val uint32) error {
	if !c.noMatchTransfer {
		ops := []xferOp{
			{req: ReqDP | ReqWrite | DPSelect, val: 0},
			{req: ReqAP | ReqWrite | APCSW, val: CSWBase | CSWSize32 | CSWAddrIncOff},
			{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSRegRdy},
			{req: ReqAP | ReqWrite | APTAR, val: RegDCRDR},
			{req: ReqAP | ReqWrite | APDRW, val: val},
			{req: ReqAP | ReqWrite | APTAR, val: RegDCRSR},
			{req: ReqAP | ReqWrite | APDRW, val: (1 << 16) | uint32(reg)},
			{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
			{req: ReqAP | ReqRead | ReqMatchValue | APDRW, val: DHCSRSRegRdy},
		}
		// 3 + 9*5 = 48 bytes: fits even in 64-byte HID / wired USB frames!
		if _, err := c.execTransfer(ctx, fmt.Sprintf("WriteCoreReg(R%d)", reg), ops); err == nil {
			c.lastSelect, c.hasSelect = 0, true
			c.lastCSW, c.hasCSW = CSWBase|CSWSize32|CSWAddrIncOff, true
			return nil
		} else if isTransientSWDError(err) {
			c.recoverSWDBus(ctx)
		} else if isMatchMismatch(err) {
			// Core might be slow to set S_REGRDY or not halted; fall through to explicit poll.
		} else {
			c.noMatchTransfer = true
		}
	}

	if err := c.WriteMem32(ctx, RegDCRDR, val); err != nil {
		return err
	}
	if err := c.WriteMem32(ctx, RegDCRSR, (1<<16)|uint32(reg)); err != nil {
		return err
	}
	deadline := time.Now().Add(2500 * time.Millisecond)
	var lastErr error
	for attempts := 0; attempts < 6 || time.Now().Before(deadline); attempts++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		dhcsr, err := c.ReadMem32(ctx, RegDHCSR)
		if err == nil && (dhcsr&DHCSRSRegRdy) != 0 {
			return nil
		}
		if err != nil {
			lastErr = err
		}
		time.Sleep(1 * time.Millisecond)
	}
	if lastErr != nil {
		return fmt.Errorf("写入内核寄存器 R%d 失败: %w", reg, lastErr)
	}
	return fmt.Errorf("写入内核寄存器 R%d 超时", reg)
}

// ReadCoreReg reads a Cortex-M core register (0..15, 16=xPSR).
func (c *Client) ReadCoreReg(ctx context.Context, reg uint8) (uint32, error) {
	if !c.noMatchTransfer {
		ops := []xferOp{
			{req: ReqDP | ReqWrite | DPSelect, val: 0},
			{req: ReqAP | ReqWrite | APCSW, val: CSWBase | CSWSize32 | CSWAddrIncOff},
			{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSRegRdy},
			{req: ReqAP | ReqWrite | APTAR, val: RegDCRSR},
			{req: ReqAP | ReqWrite | APDRW, val: uint32(reg)},
			{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
			{req: ReqAP | ReqRead | ReqMatchValue | APDRW, val: DHCSRSRegRdy},
			{req: ReqAP | ReqWrite | APTAR, val: RegDCRDR},
			{req: ReqAP | ReqRead | APDRW},
		}
		// 3 + 8*5 + 1 = 44 bytes: fits even in 64-byte HID / wired USB frames!
		if vals, err := c.execTransfer(ctx, fmt.Sprintf("ReadCoreReg(R%d)", reg), ops); err == nil && len(vals) == 1 {
			c.lastSelect, c.hasSelect = 0, true
			c.lastCSW, c.hasCSW = CSWBase|CSWSize32|CSWAddrIncOff, true
			return vals[0], nil
		} else if isTransientSWDError(err) {
			c.recoverSWDBus(ctx)
		} else if !isMatchMismatch(err) {
			c.noMatchTransfer = true
		}
	}

	if err := c.WriteMem32(ctx, RegDCRSR, uint32(reg)); err != nil {
		return 0, err
	}
	deadline := time.Now().Add(2500 * time.Millisecond)
	var lastErr error
	for attempts := 0; attempts < 6 || time.Now().Before(deadline); attempts++ {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		dhcsr, err := c.ReadMem32(ctx, RegDHCSR)
		if err == nil && (dhcsr&DHCSRSRegRdy) != 0 {
			return c.ReadMem32(ctx, RegDCRDR)
		}
		if err != nil {
			lastErr = err
		}
		time.Sleep(1 * time.Millisecond)
	}
	if lastErr != nil {
		return 0, fmt.Errorf("读取内核寄存器 R%d 失败: %w", reg, lastErr)
	}
	return 0, fmt.Errorf("读取内核寄存器 R%d 超时", reg)
}

type coreRegPair struct {
	id  uint8
	val uint32
}

var errResumeUnknown = errors.New("无法确认烧录算法是否已启动，已停止重试")

// writeCoreRegsAndResumeBatched packs all core register writes (each verified via probe-local
// MatchValue on DHCSR.S_REGRDY) plus the final DHCSR Resume write into as few DAP_Transfer
// packets as PacketSize allows (1 single packet on >=512B WinUSB/MUX; 6 packets on 64B HID/USB).
func (c *Client) writeCoreRegsAndResumeBatched(ctx context.Context, regs []coreRegPair) error {
	pktSz := c.tr.PacketSize()
	if pktSz < 64 {
		pktSz = 64
	}
	// Each register uses 6 ops * 5B = 30B.
	// Chunk 0 includes DPSelect(5B) + APCSW(5B) + MatchMask(5B) = 15B header; last chunk appends Resume(10B).
	idx := 0
	for idx < len(regs) {
		var ops []xferOp
		budget := pktSz - 3
		if idx == 0 || !c.hasSelect || c.lastSelect != 0 || !c.hasCSW || c.lastCSW != (CSWBase|CSWSize32|CSWAddrIncOff) {
			ops = append(ops,
				xferOp{req: ReqDP | ReqWrite | DPSelect, val: 0},
				xferOp{req: ReqAP | ReqWrite | APCSW, val: CSWBase | CSWSize32 | CSWAddrIncOff},
				xferOp{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSRegRdy},
			)
			budget -= 15
		} else {
			ops = append(ops, xferOp{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSRegRdy})
			budget -= 5
		}

		maxRegs := budget / 30
		if maxRegs < 1 {
			maxRegs = 1
		}
		end := idx + maxRegs
		if end > len(regs) {
			end = len(regs)
		}
		// If this is the final chunk and Resume (10B) won't fit alongside all remaining regs, leave 1 reg for next chunk.
		if end == len(regs) && (end-idx)*30+10 > budget && end-idx > 1 {
			end--
		}

		for _, rg := range regs[idx:end] {
			ops = append(ops,
				xferOp{req: ReqAP | ReqWrite | APTAR, val: RegDCRDR},
				xferOp{req: ReqAP | ReqWrite | APDRW, val: rg.val},
				xferOp{req: ReqAP | ReqWrite | APTAR, val: RegDCRSR},
				xferOp{req: ReqAP | ReqWrite | APDRW, val: (1 << 16) | uint32(rg.id)},
				xferOp{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
				xferOp{req: ReqAP | ReqRead | ReqMatchValue | APDRW, val: DHCSRSRegRdy},
			)
		}

		isLast := end == len(regs)
		canAppendResume := isLast && (end-idx)*30+10 <= budget
		if canAppendResume {
			ops = append(ops,
				xferOp{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
				xferOp{req: ReqAP | ReqWrite | APDRW, val: DHCSRKey | DHCSRCDebugEn},
			)
		}

		if _, err := c.execTransfer(ctx, "BatchSetupRAMCall", ops); err != nil {
			// The final DRW can start an erase or program operation even when
			// its acknowledgement or the following RDBUFF read is lost.
			var se *SWDError
			if canAppendResume && (!errors.As(err, &se) || se.Completed >= len(ops)-1) {
				return fmt.Errorf("%w: %w", errResumeUnknown, err)
			}
			return err
		}
		c.lastSelect, c.hasSelect = 0, true
		c.lastCSW, c.hasCSW = CSWBase|CSWSize32|CSWAddrIncOff, true
		idx = end

		if isLast && !canAppendResume {
			if err := c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn); err != nil {
				return fmt.Errorf("%w: %w", errResumeUnknown, err)
			}
		}
	}
	return nil
}

// pollHaltAndReadR0Batched checks DHCSR.S_HALT via probe-local MatchValue and, once halted,
// immediately reads R0 in the exact same 59-byte DAP_Transfer packet.
func (c *Client) pollHaltAndReadR0Batched(ctx context.Context) (r0 uint32, halted bool, err error) {
	ops := []xferOp{
		{req: ReqDP | ReqWrite | DPSelect, val: 0},
		{req: ReqAP | ReqWrite | APCSW, val: CSWBase | CSWSize32 | CSWAddrIncOff},
		{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSHalt},
		{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
		{req: ReqAP | ReqRead | ReqMatchValue | APDRW, val: DHCSRSHalt},
		{req: ReqAP | ReqWrite | APTAR, val: RegDCRSR},
		{req: ReqAP | ReqWrite | APDRW, val: 0},
		{req: ReqDP | ReqWrite | ReqMatchMask, val: DHCSRSRegRdy},
		{req: ReqAP | ReqWrite | APTAR, val: RegDHCSR},
		{req: ReqAP | ReqRead | ReqMatchValue | APDRW, val: DHCSRSRegRdy},
		{req: ReqAP | ReqWrite | APTAR, val: RegDCRDR},
		{req: ReqAP | ReqRead | APDRW},
	}
	vals, xerr := c.execTransfer(ctx, "PollHaltAndReadR0", ops)
	if xerr == nil && len(vals) == 1 {
		c.lastSelect, c.hasSelect = 0, true
		c.lastCSW, c.hasCSW = CSWBase|CSWSize32|CSWAddrIncOff, true
		return vals[0], true, nil
	}
	if isMatchMismatch(xerr) {
		return 0, false, nil
	}
	return 0, false, xerr
}

// CallRAMFunction sets up R0..R3, R9 (StaticBase for RWPI .FLM), SP, LR (BKPT), PC (Thumb),
// xPSR (0x01000000), PRIMASK=1, resumes execution, waits for BKPT halt, and returns R0!
func (c *Client) CallRAMFunction(
	ctx context.Context,
	pcAddr, bkptAddr, spAddr, staticBase uint32,
	r0, r1, r2, r3 uint32,
	timeout time.Duration,
) (uint32, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	regs := []coreRegPair{
		{20, 0x00000001},          // PRIMASK = 1 (keep interrupts masked during Flash algo!)
		{0, r0},
		{1, r1},
		{2, r2},
		{3, r3},
		{9, staticBase},           // R9 = StaticBase (ARM RWPI global data base!)
		{13, spAddr & ^uint32(7)}, // AAPCS 8-byte aligned SP
		{14, bkptAddr | 1},        // LR -> BKPT in Thumb state
		{15, pcAddr | 1},          // PC -> entry in Thumb state
		{16, 0x01000000},          // xPSR Thumb T-bit
	}

	resumed := false
	if !c.noMatchTransfer {
		err := c.writeCoreRegsAndResumeBatched(ctx, regs)
		if isTransientSWDError(err) && !errors.Is(err, errResumeUnknown) && ctx.Err() == nil {
			c.recoverSWDBus(ctx)
			_ = c.Halt(ctx)
			err = c.writeCoreRegsAndResumeBatched(ctx, regs)
		}
		if errors.Is(err, errResumeUnknown) {
			return 0, err
		}
		if err == nil {
			resumed = true
		} else {
			c.recoverSWDBus(ctx)
			_ = c.Halt(ctx)
			if !isTransientSWDError(err) && !isMatchMismatch(err) {
				c.noMatchTransfer = true
			}
		}
	}

	if !resumed {
		for _, rg := range regs {
			if err := c.WriteCoreReg(ctx, rg.id, rg.val); err != nil {
				return 0, err
			}
		}
		if err := c.WriteMem32(ctx, RegDHCSR, DHCSRKey|DHCSRCDebugEn); err != nil {
			return 0, fmt.Errorf("恢复内核执行算法失败: %w", err)
		}
	}

	// Poll S_HALT (hit BKPT) with adaptive backoff; use single-packet MatchValue+ReadR0 when supported.
	deadline := time.Now().Add(timeout)
	sleepDur := 1 * time.Millisecond
	for attempts := 0; ; attempts++ {
		if err := ctx.Err(); err != nil {
			_ = c.Halt(context.Background())
			return 0, err
		}
		if !c.noMatchTransfer {
			retVal, halted, perr := c.pollHaltAndReadR0Batched(ctx)
			if perr == nil && halted {
				return retVal, nil
			}
			if perr != nil {
				if isTransientSWDError(perr) {
					c.recoverSWDBus(ctx)
				} else {
					c.noMatchTransfer = true
				}
			}
		} else {
			dhcsr, err := c.ReadMem32(ctx, RegDHCSR)
			if err == nil && (dhcsr&DHCSRSHalt) != 0 {
				return c.ReadCoreReg(ctx, 0)
			}
		}
		if attempts >= 4 && !time.Now().Before(deadline) {
			_ = c.Halt(context.Background())
			return 0, fmt.Errorf("目标 RAM 烧录算法执行超时 (%v)", timeout)
		}
		time.Sleep(sleepDur)
		if sleepDur < 15*time.Millisecond {
			sleepDur = sleepDur * 3 / 2
		}
	}
}
