package dap

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
)

// mockTarget simulates a CMSIS-DAP v2 probe attached to an ARM Cortex-M AHB-AP with 1 KiB TAR wrap!
type mockTarget struct {
	pktSize     int
	pktCount    int
	dpSelect    uint32
	csw         uint32
	tar         uint32
	matchMask   uint32
	coreRegs    [32]uint32
	halted      bool
	mem          map[uint32]byte
	blockRuns    int
	resumes      int
	execPackets  int
	faultNextN   int
	faultBlockAt int // 1-based blockRuns index to inject a partial short 0x7F read fault
	permFaultBlk bool
}

func newMockTarget(pktSize, pktCount int) *mockTarget {
	return &mockTarget{
		pktSize:   pktSize,
		pktCount:  pktCount,
		matchMask: 0xFFFFFFFF,
		halted:    true,
		mem:       make(map[uint32]byte),
	}
}

func (m *mockTarget) PacketSize() int  { return m.pktSize }
func (m *mockTarget) PacketCount() int { return m.pktCount }
func (m *mockTarget) ProbeInfo() ProbeInfo {
	return ProbeInfo{PacketSize: m.pktSize, PacketCount: m.pktCount}
}
func (m *mockTarget) Close() error { return nil }

func (m *mockTarget) writeWord(addr, val uint32, sizeMode uint32) {
	switch addr & ^uint32(3) {
	case RegDHCSR:
		if (val & DHCSRCHalt) != 0 {
			m.halted = true
		} else {
			// Simulate immediate BKPT return with R0 = R0 + R1
			m.resumes++
			m.coreRegs[0] = m.coreRegs[0] + m.coreRegs[1]
			m.halted = true
		}
		return
	case RegDCRSR:
		reg := val & 0x1F
		if (val & (1 << 16)) != 0 {
			m.coreRegs[reg] = m.readWord(RegDCRDR)
		} else {
			a := RegDCRDR
			v := m.coreRegs[reg]
			m.mem[a], m.mem[a+1], m.mem[a+2], m.mem[a+3] = byte(v), byte(v>>8), byte(v>>16), byte(v>>24)
		}
		return
	}
	switch sizeMode {
	case CSWSize8:
		lane := (addr & 3) * 8
		m.mem[addr] = byte((val >> lane) & 0xFF)
	case CSWSize16:
		lane := (addr & 2) * 8
		v16 := uint16((val >> lane) & 0xFFFF)
		m.mem[addr&^1] = byte(v16)
		m.mem[(addr&^1)+1] = byte(v16 >> 8)
	default:
		a := addr & ^uint32(3)
		m.mem[a] = byte(val)
		m.mem[a+1] = byte(val >> 8)
		m.mem[a+2] = byte(val >> 16)
		m.mem[a+3] = byte(val >> 24)
	}
}

func (m *mockTarget) readWord(addr uint32) uint32 {
	a := addr & ^uint32(3)
	if a == RegDHCSR {
		st := DHCSRCDebugEn | DHCSRSRegRdy
		if m.halted {
			st |= DHCSRSHalt
		}
		return st
	}
	return uint32(m.mem[a]) |
		(uint32(m.mem[a+1]) << 8) |
		(uint32(m.mem[a+2]) << 16) |
		(uint32(m.mem[a+3]) << 24)
}

func (m *mockTarget) advanceTAR() {
	if (m.csw & 0x30) == CSWAddrIncSingle {
		// Strict ARM AHB-AP rule: only lower 10 bits [9:0] increment!
		low := (m.tar + 4) & 0x3FF
		m.tar = (m.tar & ^uint32(0x3FF)) | low
	}
}

func (m *mockTarget) execSingle(cmd []byte) ([]byte, int) {
	switch cmd[0] {
	case CmdConnect:
		return []byte{CmdConnect, PortSWD}, 2
	case CmdDisconnect:
		return []byte{CmdDisconnect, 0}, 1
	case CmdSWJClock:
		return []byte{CmdSWJClock, 0}, 5
	case CmdTransferConfigure:
		return []byte{CmdTransferConfigure, 0}, 6
	case CmdSWDConfigure:
		return []byte{CmdSWDConfigure, 0}, 2
	case CmdWriteAbort:
		return []byte{CmdWriteAbort, 0}, 6
	case CmdSWJSequence:
		bits := int(cmd[1])
		if bits == 0 {
			bits = 256
		}
		return []byte{CmdSWJSequence, 0}, 2 + (bits+7)/8
	case CmdTransfer:
		cnt := int(cmd[2])
		pos := 3
		if m.faultNextN > 0 {
			m.faultNextN--
			for i := 0; i < cnt; i++ {
				req := cmd[pos]
				pos++
				if (req&ReqRead) == 0 || (req&(ReqMatchValue|ReqMatchMask)) != 0 {
					pos += 4
				}
			}
			return []byte{CmdTransfer, 0, 0x04}, pos
		}
		resp := []byte{CmdTransfer, uint8(cnt), 0x01}
		completed := 0
		for i := 0; i < cnt; i++ {
			req := cmd[pos]
			pos++
			if (req & ReqMatchMask) != 0 {
				m.matchMask = binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				completed++
				continue
			}
			ap := (req & ReqAP) != 0
			rd := (req & ReqRead) != 0
			addr := req & 0x0C
			if (req & ReqMatchValue) != 0 {
				want := binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				var got uint32
				if !ap {
					if addr == DPIDR {
						got = 0x2BA01477
					} else if addr == DPCtrlStat {
						got = 0xF0000000
					}
				} else if addr == APDRW {
					got = m.readWord(m.tar)
					m.advanceTAR()
				}
				completed++
				if (got & m.matchMask) != (want & m.matchMask) {
					resp[1] = uint8(completed)
					resp[2] = 0x11
					for j := i + 1; j < cnt; j++ {
						r2 := cmd[pos]
						pos++
						if (r2&ReqRead) == 0 || (r2&(ReqMatchValue|ReqMatchMask)) != 0 {
							pos += 4
						}
					}
					return resp, pos
				}
				continue
			}
			if rd {
				var val uint32
				if !ap {
					if addr == DPIDR {
						val = 0x2BA01477
					} else if addr == DPCtrlStat {
						val = 0xF0000000
					}
				} else if addr == APDRW {
					val = m.readWord(m.tar)
					m.advanceTAR()
				}
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], val)
				resp = append(resp, b[:]...)
				completed++
			} else {
				val := binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				if !ap && addr == DPSelect {
					m.dpSelect = val
				} else if ap && addr == APCSW {
					m.csw = val
				} else if ap && addr == APTAR {
					m.tar = val
				} else if ap && addr == APDRW {
					m.writeWord(m.tar, val, m.csw&0x07)
					m.advanceTAR()
				}
				completed++
			}
		}
		resp[1] = uint8(completed)
		return resp, pos
	case CmdTransferBlock:
		m.blockRuns++
		cnt := int(binary.LittleEndian.Uint16(cmd[2:4]))
		req := cmd[4]
		rd := (req & ReqRead) != 0
		if rd && (m.permFaultBlk || (m.faultBlockAt > 0 && m.blockRuns == m.faultBlockAt)) {
			// Simulate ESP32 handle_transfer_block aborting early at word 3 (< cnt) on SWD parity/bus fault:
			// returns only 4 + 3*4 = 16 bytes with status=0x04!
			partial := 3
			if partial > cnt {
				partial = 0
			}
			resp := make([]byte, 4+partial*4)
			resp[0] = CmdTransferBlock
			binary.LittleEndian.PutUint16(resp[1:3], uint16(partial))
			resp[3] = 0x04
			return resp, 5
		}
		resp := []byte{CmdTransferBlock, cmd[2], cmd[3], 0x01}
		if rd {
			for i := 0; i < cnt; i++ {
				v := m.readWord(m.tar)
				m.advanceTAR()
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], v)
				resp = append(resp, b[:]...)
			}
			return resp, 5
		}
		for i := 0; i < cnt; i++ {
			v := binary.LittleEndian.Uint32(cmd[5+i*4 : 9+i*4])
			m.writeWord(m.tar, v, m.csw&0x07)
			m.advanceTAR()
		}
		return resp, 5 + cnt*4
	}
	return []byte{cmd[0]}, 1
}

func (m *mockTarget) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	m.execPackets++
	if cmd[0] == CmdExecuteCommands {
		num := int(cmd[1])
		pos := 2
		out := []byte{CmdExecuteCommands, cmd[1]}
		for i := 0; i < num; i++ {
			r, used := m.execSingle(cmd[pos:])
			out = append(out, r...)
			pos += used
		}
		return out, nil
	}
	r, _ := m.execSingle(cmd)
	return r, nil
}

func (m *mockTarget) ExecDAPBatch(ctx context.Context, cmds [][]byte) ([][]byte, error) {
	out := make([][]byte, len(cmds))
	for i, c := range cmds {
		r, err := m.ExecDAP(ctx, c)
		if err != nil {
			return nil, err
		}
		out[i] = r
	}
	return out, nil
}

func TestSWDBlock1KBoundaryAndPacketSizes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pktSize int
		pktCnt  int
	}{
		{"WiredUSB_64B", 64, 1},
		{"VirtualWinUSB_512B", 512, 8},
		{"RemoteDirect_1088B", 1088, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockTarget(tc.pktSize, tc.pktCnt)
			cli := NewClient(mock)
			ctx := context.Background()
			dpidr, err := cli.ConnectSWD(ctx, 4_000_000)
			if err != nil {
				t.Fatalf("ConnectSWD: %v", err)
			}
			if dpidr != 0x2BA01477 {
				t.Fatalf("unexpected DPIDR 0x%08X", dpidr)
			}

			// Start intentionally near a 1 KiB boundary (0x200003EC) and span 3.5 KiB!
			startAddr := uint32(0x200003EC)
			payload := make([]byte, 3587)
			for i := range payload {
				payload[i] = byte((i*37 + 13) & 0xFF)
			}
			if err := cli.WriteMemBlock(ctx, startAddr, payload, 0xFF); err != nil {
				t.Fatalf("WriteMemBlock: %v", err)
			}
			got, err := cli.ReadMemBlock(ctx, startAddr, len(payload))
			if err != nil {
				t.Fatalf("ReadMemBlock: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("ReadMemBlock mismatch on %s", tc.name)
			}

			// Verify 16-bit Option Byte halfword byte-lane access at 0x1FFFF800 & 0x1FFFF802
			if err := cli.WriteMem16(ctx, 0x1FFFF800, 0x5AA5); err != nil {
				t.Fatalf("WriteMem16: %v", err)
			}
			if err := cli.WriteMem16(ctx, 0x1FFFF802, 0x00FF); err != nil {
				t.Fatalf("WriteMem16(odd halfword): %v", err)
			}
			h0, err := cli.ReadMem16(ctx, 0x1FFFF800)
			if err != nil || h0 != 0x5AA5 {
				t.Fatalf("ReadMem16(0x1FFFF800) = 0x%04X, err=%v", h0, err)
			}
			h1, err := cli.ReadMem16(ctx, 0x1FFFF802)
			if err != nil || h1 != 0x00FF {
				t.Fatalf("ReadMem16(0x1FFFF802) = 0x%04X, err=%v", h1, err)
			}
		})
	}
}

func TestIdentifyTargetPY32F0DevIDZero(t *testing.T) {
	mock := newMockTarget(512, 4)
	// PY32F002A/F003/F030: Cortex-M0+ CPUID and 0x40015800 with DEV_ID=0x000, non-zero REV_ID=0x1000
	mock.writeWord(RegCPUID, 0x410CC601, CSWSize32)
	mock.writeWord(0x40015800, 0x10000000, CSWSize32)

	cli := NewClient(mock)
	ctx := context.Background()
	if _, err := cli.ConnectSWD(ctx, 2_000_000); err != nil {
		t.Fatalf("ConnectSWD: %v", err)
	}
	info, err := cli.IdentifyTarget(ctx)
	if err != nil {
		t.Fatalf("IdentifyTarget: %v", err)
	}
	if info.OBKind != OBKindPY32F0 || info.Family != "PY32F0" {
		t.Fatalf("expected PY32F0 identification for DEV_ID=0x000/REV_ID=0x1000, got %+v", info)
	}
}

func TestBatchedCallRAMFunctionAndTransientFaultRecovery(t *testing.T) {
	mock := newMockTarget(512, 8)
	cli := NewClient(mock)
	ctx := context.Background()
	if _, err := cli.ConnectSWD(ctx, 2_000_000); err != nil {
		t.Fatalf("ConnectSWD: %v", err)
	}

	// 1. Verify CallRAMFunction completes in just 2 packets on a >=512B transport (down from 35+ packets).
	before := mock.execPackets
	ret, err := cli.CallRAMFunction(ctx, 0x20000008, 0x200001A0, 0x200005A8, 0x20000188, 100, 23, 0, 0, 3_000_000_000)
	if err != nil {
		t.Fatalf("CallRAMFunction: %v", err)
	}
	if ret != 123 {
		t.Fatalf("expected simulated R0=123, got %d", ret)
	}
	used := mock.execPackets - before
	if used != 2 {
		t.Fatalf("expected 2 CMSIS-DAP packets for batched CallRAMFunction on 512B transport, got %d", used)
	}

	// 2. Inject a transient SWD ACK FAULT (0x04) on the next debug transfer and verify automatic ABORT recovery!
	mock.faultNextN = 1
	ret2, err := cli.CallRAMFunction(ctx, 0x20000008, 0x200001A0, 0x200005A8, 0x20000188, 500, 12, 0, 0, 3_000_000_000)
	if err != nil || ret2 != 512 {
		t.Fatalf("expected transient SWD fault auto-recovery (R0=512), got ret=%d err=%v", ret2, err)
	}
}

func TestIdentifyTargetCW32L012FromOTP(t *testing.T) {
	mock := newMockTarget(512, 8)
	// Cortex-M0+ CPUID + WHXY CW32L012 OTP ASCII signature at 0x001007E0 ("CW32L012") + 64KB flag at 0x40004304
	mock.writeWord(RegCPUID, 0x410CC601, CSWSize32)
	mock.writeWord(0x001007E0, 0x32335743, CSWSize32) // "CW32"
	mock.writeWord(0x001007E4, 0x3231304C, CSWSize32) // "L012"
	mock.writeWord(0x40004304, 1<<6, CSWSize32)       // 64KB density bit

	cli := NewClient(mock)
	ctx := context.Background()
	if _, err := cli.ConnectSWD(ctx, 2_000_000); err != nil {
		t.Fatalf("ConnectSWD: %v", err)
	}
	info, err := cli.IdentifyTarget(ctx)
	if err != nil {
		t.Fatalf("IdentifyTarget: %v", err)
	}
	if info.Name != "CW32L012" || info.Family != "CW32L0" || info.FlashBase != 0x00000000 || info.FlashSizeKB != 64 || info.RAMSize != 8192 {
		t.Fatalf("unexpected CW32L012 target info: %+v", info)
	}
}

func TestReadMemBlockShort0x7FFaultRecoveryAndIsFault(t *testing.T) {
	mock := newMockTarget(512, 8)
	cli := NewClient(mock)
	ctx := context.Background()
	if _, err := cli.ConnectSWD(ctx, 2_000_000); err != nil {
		t.Fatalf("ConnectSWD: %v", err)
	}

	want := make([]byte, 4096)
	for i := range want {
		want[i] = byte((i*17 + 5) & 0xFF)
		mock.mem[uint32(i)] = want[i]
	}

	// 1. Transient partial-block fault on the 4th block read inside a 4 KiB batch must self-heal and return exact bytes!
	mock.blockRuns = 0
	mock.faultBlockAt = 4
	got, err := cli.ReadMemBlock(ctx, 0x00000000, len(want))
	if err != nil {
		t.Fatalf("ReadMemBlock should recover from transient partial 0x7F block fault, got: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadMemBlock recovered bytes mismatch")
	}

	// 2. Permanent Flash ACK FAULT (e.g. RDP Level 1) must surface as *SWDError (IsFault==true), NOT "unexpected 0x7F batch read response"!
	mock.permFaultBlk = true
	_, err = cli.ReadMemBlock(ctx, 0x00000000, 4096)
	if !IsFault(err) {
		t.Fatalf("expected IsFault(err)==true on permanent 0x7F read block fault, got: %v", err)
	}
}

func TestIdentifyTargetExtendedProtectionFamilies(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name      string
		setup     func(m *mockTarget)
		wantOB    OptionByteKind
		wantFam   string
		wantSize  uint32
	}{
		{
			name: "STM32C031",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				m.writeWord(0x40015800, 0x10000453, CSWSize32)
				m.writeWord(0x1FFF75A0, 32, CSWSize16)
			},
			wantOB: OBKindSTM32G0, wantFam: "STM32C0", wantSize: 32,
		},
		{
			name: "STM32L071",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				m.writeWord(0x40015800, 0x20000447, CSWSize32)
				m.writeWord(0x1FF8007C, 192, CSWSize16)
			},
			wantOB: OBKindSTM32L0, wantFam: "STM32L0", wantSize: 192,
		},
		{
			name: "STM32WLE5",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x10000497, CSWSize32)
				m.writeWord(0x1FFF75E0, 256, CSWSize16)
			},
			wantOB: OBKindSTM32WL, wantFam: "STM32WL", wantSize: 256,
		},
		{
			name: "STM32WB35",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x10000496, CSWSize32)
				m.writeWord(0x1FFF75E0, 512, CSWSize16)
			},
			wantOB: OBKindSTM32WL, wantFam: "STM32WB", wantSize: 512,
		},
		{
			name: "STM32L552",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FD213, CSWSize32)
				m.writeWord(0xE0044000, 0x20000472, CSWSize32)
				m.writeWord(0x0BFA05E0, 512, CSWSize16)
			},
			wantOB: OBKindSTM32U5, wantFam: "STM32L5", wantSize: 512,
		},
		{
			name: "STM32U575",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FD214, CSWSize32)
				m.writeWord(0xE0044000, 0x10000482, CSWSize32)
				m.writeWord(0x0BFA07A0, 2048, CSWSize16)
			},
			wantOB: OBKindSTM32U5, wantFam: "STM32U5", wantSize: 2048,
		},
		{
			name: "CW32F030_OTP",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				m.writeWord(0x001007E0, 0x32335743, CSWSize32) // "CW32"
				m.writeWord(0x001007E4, 0x30333046, CSWSize32) // "F030"
			},
			wantOB: OBKindCW32, wantFam: "CW32F0", wantSize: 64,
		},
		{
			name: "CW32L083_OTP_unverified_OB",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				m.writeWord(0x001007E0, 0x32335743, CSWSize32) // "CW32"
				m.writeWord(0x001007E4, 0x3338304C, CSWSize32) // "L083"
			},
			wantOB: OBKindNone, wantFam: "CW32L0", wantSize: 256,
		},
		{
			name: "CW32L012_RDPLevel1_Fallback",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				// OTP at 0x001007E0 unreadable (0), SYSCTRL->ISR/AHBEN + ISP density + CR1.SECURITY=1
				m.writeWord(0x40004010, 0x00000001, CSWSize32)
				m.writeWord(0x40004030, 0x00000002, CSWSize32)
				m.writeWord(0x40004304, 1<<6, CSWSize32)
				m.writeWord(0x40022000, 1<<5, CSWSize32)
			},
			wantOB: OBKindCW32, wantFam: "CW32L0", wantSize: 64,
		},
		{
			name: "AT32F435_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x70084540, CSWSize32)
				m.writeWord(0x1FFFF7E0, 1024, CSWSize16)
			},
			wantOB: OBKindAT32, wantFam: "AT32F435", wantSize: 1024,
		},
		{
			name: "AT32F421_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x500201C0, CSWSize32)
				m.writeWord(0x1FFFF7E0, 64, CSWSize16)
			},
			wantOB: OBKindAT32, wantFam: "AT32F421", wantSize: 64,
		},
		{
			name: "AT32F423_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x700A324C, CSWSize32)
				m.writeWord(0x1FFFF7E0, 256, CSWSize16)
			},
			wantOB: OBKindAT32, wantFam: "AT32F423", wantSize: 256,
		},
		{
			name: "N32G455_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				// N32G455: SRAM=144KB (nibble 7), DevNum=0x455 (hi=0x45, lo=0x5), Flash=512KB (8*64KB)
				m.writeWord(0xE0042000, 0x70584501, CSWSize32)
			},
			wantOB: OBKindN32, wantFam: "N32G45x", wantSize: 512,
		},
		{
			name: "N32G430_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				// N32G430: SRAM=16KB (0), DevNum=0x430 (hi=0x43, lo=0x0), Flash=64KB (1*64KB)
				m.writeWord(0xE0042000, 0x00014301, CSWSize32)
			},
			wantOB: OBKindN32, wantFam: "N32G430", wantSize: 64,
		},
		{
			name: "MM32F3270_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x412FC231, CSWSize32)
				m.writeWord(0x40007080, 0xCC9AA0E7, CSWSize32)
			},
			wantOB: OBKindMM32, wantFam: "MM32F3270", wantSize: 512,
		},
		{
			name: "MM32SPIN05_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC200, CSWSize32)
				m.writeWord(0x40013400, 0xCC4460B1, CSWSize32)
			},
			wantOB: OBKindMM32, wantFam: "MM32SPIN", wantSize: 32,
		},
		{
			name: "HC32L110_FlashSize",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410CC601, CSWSize32)
				m.writeWord(0x00100C70, 32768, CSWSize32)
				m.writeWord(0x40020020, 0x00000000, CSWSize32)
			},
			wantOB: OBKindHC32M0, wantFam: "HC32L110", wantSize: 32,
		},
		{
			name: "AGM32PF100_DBG",
			setup: func(m *mockTarget) {
				m.writeWord(RegCPUID, 0x410FC241, CSWSize32)
				m.writeWord(0xE0042000, 0x10000601, CSWSize32)
			},
			wantOB: OBKindAGM32, wantFam: "AGM32PF", wantSize: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newMockTarget(512, 8)
			tc.setup(mock)
			cli := NewClient(mock)
			if _, err := cli.ConnectSWD(ctx, 2_000_000); err != nil {
				t.Fatalf("ConnectSWD: %v", err)
			}
			info, err := cli.IdentifyTarget(ctx)
			if err != nil {
				t.Fatalf("IdentifyTarget: %v", err)
			}
			if info.OBKind != tc.wantOB || info.Family != tc.wantFam || info.FlashSizeKB != tc.wantSize {
				t.Fatalf("%s: got OB=%q Fam=%q Size=%dKB, want OB=%q Fam=%q Size=%dKB",
					tc.name, info.OBKind, info.Family, info.FlashSizeKB, tc.wantOB, tc.wantFam, tc.wantSize)
			}
		})
	}
}
