package flasher

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

// simSTM32Target emulates a Cortex-M0 STM32G0 / STM32F0 over CMSIS-DAP v2 for end-to-end
// unit testing of FLM RAM execution (including R9 StaticBase!) and Read/Write Protection!
type simSTM32Target struct {
	csw       uint32
	tar       uint32
	matchMask uint32
	mem       map[uint32]byte
	coreRegs [32]uint32
	halted   bool

	// Simulated STM32G0 Flash & Option Byte registers
	g0FlashCR uint32
	g0Optr    uint32
	g0Wrp1ar  uint32
	g0Wrp1br  uint32
	g0Wrp2ar  uint32
	g0Wrp2br  uint32
	unlockSeq int
	optSeq    int
	crWrites  []uint32
	memWrites map[uint32][]uint32

	// Track FLM RAM function invocations
	flmCalls    []simFLMCall
	lastR9      uint32
	lastPRIMASK uint32

	// Access ports: AP 0 is the AHB-AP, AP 1 the Nordic CTRL-AP when ctrlAP is set.
	sel          uint32
	ctrlAP       bool
	nrfLocked    bool
	ctrlAPWrites []simAPWrite
	onWrite      func(addr, val uint32)
	readHook     func(addr uint32) (uint32, bool)
	writeHook    func(addr, val uint32) bool
}

type simAPWrite struct {
	reg uint8
	val uint32
}

func (s *simSTM32Target) readCtrlAP(reg uint8) uint32 {
	switch reg {
	case dap.NRFCtrlAPIDR:
		return dap.NRF52CtrlAPIDR
	case dap.NRFCtrlAPProtStatus:
		if s.nrfLocked {
			return 0
		}
		return 1
	}
	return 0
}

func (s *simSTM32Target) writeCtrlAP(reg uint8, val uint32) {
	s.ctrlAPWrites = append(s.ctrlAPWrites, simAPWrite{reg, val})
	if reg == dap.NRFCtrlAPEraseAll && val == 1 {
		s.put32(dap.NRF52UICRAPProtect, 0xFFFFFFFF)
		s.nrfLocked = false
	}
}

type simFLMCall struct {
	pc             uint32
	r0, r1, r2, r3 uint32
}

func newSimSTM32G0() *simSTM32Target {
	s := &simSTM32Target{
		matchMask: 0xFFFFFFFF,
		mem:       make(map[uint32]byte),
		memWrites: make(map[uint32][]uint32),
		halted:    true,
		g0FlashCR: (1 << 31) | (1 << 30), // LOCK | OPTLOCK
		g0Optr:    0xFFFFFEAA,            // RDP = 0xAA (Level 0)
		g0Wrp1ar:  0x0000007F,            // Unprotected (STRT=0x7F > END=0)
		g0Wrp1br:  0x0000007F,
		g0Wrp2ar:  0x0000007F,
		g0Wrp2br:  0x0000007F,
	}
	// Pre-populate CPUID (Cortex-M0+ = 0x410CC601) and STM32G030 DBGMCU_IDCODE (0x10000466 at 0x40015800)
	s.put32(dap.RegCPUID, 0x410CC601)
	s.put32(0x40015800, 0x10000466)
	return s
}

func (s *simSTM32Target) PacketSize() int  { return 512 }
func (s *simSTM32Target) PacketCount() int { return 8 }
func (s *simSTM32Target) ProbeInfo() dap.ProbeInfo {
	return dap.ProbeInfo{PacketSize: 512, PacketCount: 8}
}
func (s *simSTM32Target) Close() error { return nil }

func (s *simSTM32Target) put32(addr, val uint32) {
	s.mem[addr] = byte(val)
	s.mem[addr+1] = byte(val >> 8)
	s.mem[addr+2] = byte(val >> 16)
	s.mem[addr+3] = byte(val >> 24)
}

func (s *simSTM32Target) get32(addr uint32) uint32 {
	if s.readHook != nil {
		if v, ok := s.readHook(addr); ok {
			return v
		}
	}
	switch addr {
	case dap.RegDHCSR:
		if s.halted {
			return dap.DHCSRCDebugEn | dap.DHCSRSHalt | dap.DHCSRSRegRdy
		}
		return dap.DHCSRCDebugEn | dap.DHCSRSRegRdy
	case dap.RegDCRDR:
		return uint32(s.mem[dap.RegDCRDR]) | (uint32(s.mem[dap.RegDCRDR+1]) << 8) | (uint32(s.mem[dap.RegDCRDR+2]) << 16) | (uint32(s.mem[dap.RegDCRDR+3]) << 24)
	case 0x40022010: // STM32G0 FLASH_SR
		return 0 // not busy
	case 0x40022014: // STM32G0 FLASH_CR
		return s.g0FlashCR
	case 0x40022020: // STM32G0 FLASH_OPTR
		return s.g0Optr
	case 0x4002202C: // STM32G0 FLASH_WRP1AR
		return s.g0Wrp1ar
	case 0x40022030: // STM32G0 FLASH_WRP1BR
		return s.g0Wrp1br
	case 0x4002204C: // STM32G0B1/G4/L4 FLASH_WRP2AR
		return s.g0Wrp2ar
	case 0x40022050: // STM32G0B1/G4/L4 FLASH_WRP2BR
		return s.g0Wrp2br
	}
	b0, ok0 := s.mem[addr]
	b1, ok1 := s.mem[addr+1]
	b2, ok2 := s.mem[addr+2]
	b3, ok3 := s.mem[addr+3]
	if !ok0 && !ok1 && !ok2 && !ok3 && addr >= 0x08000000 && addr < 0x08100000 {
		return 0xFFFFFFFF
	}
	return uint32(b0) | (uint32(b1) << 8) | (uint32(b2) << 16) | (uint32(b3) << 24)
}

func (s *simSTM32Target) onWrite32(addr, val uint32) {
	if s.onWrite != nil {
		s.onWrite(addr, val)
	}
	if s.memWrites != nil {
		s.memWrites[addr] = append(s.memWrites[addr], val)
	}
	if s.writeHook != nil && s.writeHook(addr, val) {
		return
	}
	switch addr {
	case dap.RegDHCSR:
		if (val & dap.DHCSRCHalt) != 0 {
			s.halted = true
		} else {
			// If PC was set up for a RAM FLM call (in SRAM 0x20000000..0x200FFFFF), simulate hitting BKPT;
			// otherwise this is a normal Resume() after readback!
			if s.coreRegs[15] >= 0x20000000 && s.coreRegs[15] < 0x20100000 {
				s.simulateFLMExecution()
				s.halted = true // Hit BKPT!
			} else {
				s.halted = false
			}
		}
		return
	case dap.RegDCRSR:
		reg := val & 0x1F
		if (val & (1 << 16)) != 0 {
			s.coreRegs[reg] = s.get32(dap.RegDCRDR)
		} else {
			s.put32(dap.RegDCRDR, s.coreRegs[reg])
		}
		return
	case 0x40022008: // STM32G0 KEYR
		if val == 0x45670123 {
			s.unlockSeq = 1
		} else if val == 0xCDEF89AB && s.unlockSeq == 1 {
			s.g0FlashCR &^= (1 << 31)
			s.unlockSeq = 2
		}
		return
	case 0x4002200C: // STM32G0 OPTKEYR
		if val == 0x08192A3B && (s.g0FlashCR&(1<<31)) == 0 {
			s.optSeq = 1
		} else if val == 0x4C5D6E7F && s.optSeq == 1 {
			s.g0FlashCR &^= (1 << 30)
			s.optSeq = 2
		}
		return
	case 0x40022014: // STM32G0 FLASH_CR
		s.crWrites = append(s.crWrites, val)
		s.g0FlashCR = val
		return
	case 0x40022020: // STM32G0 FLASH_OPTR
		if (s.g0FlashCR & (1 << 30)) == 0 {
			s.g0Optr = val
		}
		return
	case 0x4002202C: // STM32G0 FLASH_WRP1AR
		if (s.g0FlashCR & (1 << 30)) == 0 {
			s.g0Wrp1ar = val
		}
		return
	case 0x40022030: // STM32G0 FLASH_WRP1BR
		if (s.g0FlashCR & (1 << 30)) == 0 {
			s.g0Wrp1br = val
		}
		return
	case 0x4002204C: // STM32G0B1/G4/L4 FLASH_WRP2AR
		if (s.g0FlashCR & (1 << 30)) == 0 {
			s.g0Wrp2ar = val
		}
		return
	case 0x40022050: // STM32G0B1/G4/L4 FLASH_WRP2BR
		if (s.g0FlashCR & (1 << 30)) == 0 {
			s.g0Wrp2br = val
		}
		return
	}
	s.put32(addr, val)
}

func (s *simSTM32Target) simulateFLMExecution() {
	pc := s.coreRegs[15] & ^uint32(1)
	r0, r1, r2, r3 := s.coreRegs[0], s.coreRegs[1], s.coreRegs[2], s.coreRegs[3]
	s.lastR9 = s.coreRegs[9]
	s.lastPRIMASK = s.coreRegs[20]
	s.flmCalls = append(s.flmCalls, simFLMCall{pc: pc, r0: r0, r1: r1, r2: r2, r3: r3})

	// Offset from RAM base 0x20000000:
	// 0x00C = EraseSector(secAddr), 0x010 = ProgramPage(addr, sz, bufAddr)
	fnOff := pc - 0x20000000
	switch fnOff {
	case 0x00C: // EraseSector(r0) -> fill 2KB sector with 0xFF
		for i := uint32(0); i < 2048; i++ {
			s.mem[r0+i] = 0xFF
		}
		s.coreRegs[0] = 0
	case 0x010: // ProgramPage(addr=r0, sz=r1, buf=r2) -> copy from RAM buf to Flash!
		for i := uint32(0); i < r1; i++ {
			s.mem[r0+i] = s.mem[r2+i]
		}
		s.coreRegs[0] = 0
	default:
		s.coreRegs[0] = 0
	}
}

func (s *simSTM32Target) advanceTAR() {
	if (s.csw & 0x30) == dap.CSWAddrIncSingle {
		low := (s.tar + 4) & 0x3FF
		s.tar = (s.tar & ^uint32(0x3FF)) | low
	}
}

func (s *simSTM32Target) execOne(cmd []byte) ([]byte, int) {
	switch cmd[0] {
	case dap.CmdConnect:
		return []byte{dap.CmdConnect, dap.PortSWD}, 2
	case dap.CmdDisconnect:
		return []byte{dap.CmdDisconnect, 0}, 1
	case dap.CmdSWJClock:
		return []byte{dap.CmdSWJClock, 0}, 5
	case dap.CmdTransferConfigure:
		return []byte{dap.CmdTransferConfigure, 0}, 6
	case dap.CmdSWDConfigure:
		return []byte{dap.CmdSWDConfigure, 0}, 2
	case dap.CmdWriteAbort:
		return []byte{dap.CmdWriteAbort, 0}, 6
	case dap.CmdSWJPins:
		return []byte{dap.CmdSWJPins, 0x80}, 7
	case dap.CmdSWJSequence:
		bits := int(cmd[1])
		if bits == 0 {
			bits = 256
		}
		return []byte{dap.CmdSWJSequence, 0}, 2 + (bits+7)/8
	case dap.CmdTransfer:
		cnt := int(cmd[2])
		pos := 3
		resp := []byte{dap.CmdTransfer, uint8(cnt), 0x01}
		fault := false
		completed := 0
		for i := 0; i < cnt; i++ {
			req := cmd[pos]
			pos++
			if (req & dap.ReqMatchMask) != 0 {
				s.matchMask = binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				completed++
				continue
			}
			ap := (req & dap.ReqAP) != 0
			rd := (req & dap.ReqRead) != 0
			addr := req & 0x0C
			if (req & dap.ReqMatchValue) != 0 {
				want := binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				var got uint32
				if !ap {
					if addr == dap.DPIDR {
						got = 0x0BC11477
					} else if addr == dap.DPCtrlStat {
						got = 0xF0000000
					}
				} else if s.sel>>24 != 0 {
					if s.ctrlAP && s.sel>>24 == 1 {
						got = s.readCtrlAP(uint8(s.sel&0xF0) | addr)
					}
				} else if s.nrfLocked {
					fault = true
				} else if addr == dap.APDRW {
					got = s.get32(s.tar & ^uint32(3))
					s.advanceTAR()
				}
				if fault {
					break
				}
				completed++
				if (got & s.matchMask) != (want & s.matchMask) {
					resp[1] = uint8(completed)
					resp[2] = 0x11
					for j := i + 1; j < cnt; j++ {
						r2 := cmd[pos]
						pos++
						if (r2&dap.ReqRead) == 0 || (r2&(dap.ReqMatchValue|dap.ReqMatchMask)) != 0 {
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
					if addr == dap.DPIDR {
						val = 0x0BC11477
					} else if addr == dap.DPCtrlStat {
						val = 0xF0000000
					}
				} else if s.sel>>24 != 0 {
					if s.ctrlAP && s.sel>>24 == 1 {
						val = s.readCtrlAP(uint8(s.sel&0xF0) | addr)
					}
				} else if s.nrfLocked {
					fault = true
				} else if addr == dap.APDRW {
					val = s.get32(s.tar & ^uint32(3))
					s.advanceTAR()
				}
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], val)
				resp = append(resp, b[:]...)
				completed++
			} else {
				val := binary.LittleEndian.Uint32(cmd[pos : pos+4])
				pos += 4
				if !ap && addr == dap.DPSelect {
					s.sel = val
				} else if ap && s.sel>>24 != 0 {
					if s.ctrlAP && s.sel>>24 == 1 {
						s.writeCtrlAP(uint8(s.sel&0xF0)|addr, val)
					}
				} else if ap && s.nrfLocked {
					fault = true
				} else if ap && addr == dap.APCSW {
					s.csw = val
				} else if ap && addr == dap.APTAR {
					s.tar = val
				} else if ap && addr == dap.APDRW {
					if (s.csw & 0x07) == dap.CSWSize16 {
						s.onWrite32(s.tar&^uint32(1), val)
					} else {
						s.onWrite32(s.tar&^uint32(3), val)
					}
					s.advanceTAR()
				}
				completed++
			}
		}
		if fault {
			return []byte{dap.CmdTransfer, 0, 0x04}, pos
		}
		resp[1] = uint8(completed)
		return resp, pos
	case dap.CmdTransferBlock:
		cnt := int(binary.LittleEndian.Uint16(cmd[2:4]))
		rd := (cmd[4] & dap.ReqRead) != 0
		if s.nrfLocked {
			used := 5
			if !rd {
				used += cnt * 4
			}
			return []byte{dap.CmdTransferBlock, 0, 0, 0x04}, used
		}
		resp := []byte{dap.CmdTransferBlock, cmd[2], cmd[3], 0x01}
		if rd {
			for i := 0; i < cnt; i++ {
				v := s.get32(s.tar & ^uint32(3))
				s.advanceTAR()
				var b [4]byte
				binary.LittleEndian.PutUint32(b[:], v)
				resp = append(resp, b[:]...)
			}
			return resp, 5
		}
		for i := 0; i < cnt; i++ {
			v := binary.LittleEndian.Uint32(cmd[5+i*4 : 9+i*4])
			s.onWrite32(s.tar&^uint32(3), v)
			s.advanceTAR()
		}
		return resp, 5 + cnt*4
	}
	return []byte{cmd[0]}, 1
}

func (s *simSTM32Target) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	if cmd[0] == dap.CmdExecuteCommands {
		n := int(cmd[1])
		pos := 2
		out := []byte{dap.CmdExecuteCommands, cmd[1]}
		for i := 0; i < n; i++ {
			r, used := s.execOne(cmd[pos:])
			out = append(out, r...)
			pos += used
		}
		return out, nil
	}
	r, _ := s.execOne(cmd)
	return r, nil
}

func TestFLMFlashVerifyAndReadWriteProtection(t *testing.T) {
	sim := newSimSTM32G0()
	swd := dap.NewClient(sim)
	ctx := context.Background()
	if _, err := swd.ConnectSWD(ctx, 4_000_000); err != nil {
		t.Fatalf("ConnectSWD: %v", err)
	}

	// Build a synthetic FLM with StaticBaseOffset=0x100, EraseSector=0x00C, ProgramPage=0x010
	flm := &flashalgo.ParsedFLM{
		Code:              make([]byte, 0x140),
		CodeBase:          0,
		CodeSize:          0x140,
		StaticBaseOffset:  0x100,
		StackSize:         512,
		InitOffset:        0x000,
		HasInit:           true,
		UnInitOffset:      0x004,
		HasUnInit:         true,
		EraseSectorOffset: 0x00C,
		HasEraseSector:    true,
		ProgramPageOffset: 0x010,
		HasProgramPage:    true,
		Device: flashalgo.FlashDeviceInfo{
			Name:     "STM32G0xx 64KB",
			DevAddr:  0x08000000,
			DevSize:  64 * 1024,
			PageSize: 256,
			ValEmpty: 0xFF,
			Sectors:  []flashalgo.FlashSector{{Size: 2048, Address: 0}},
		},
	}

	fwData := make([]byte, 700)
	for i := range fwData {
		fwData[i] = byte((i*17 + 0x5A) & 0xFF)
	}
	img, err := flashalgo.ParseFirmwareBytes("app.bin", fwData, 0x08000000)
	if err != nil {
		t.Fatalf("ParseFirmwareBytes: %v", err)
	}

	// Flash + Verify + Apply Read Protection (Level 1) + Write Protection (pages 0..3)!
	res, err := ExecuteFlash(ctx, swd, FlashOptions{
		Image:      img,
		FLM:        flm,
		AlgoName:   "STM32G0x_64.FLM",
		EraseMode:  EraseSector,
		Verify:     true,
		ResetAfter: true,
		PostProtection: &ProtectionPatch{
			RDP:         RDPModeLevel1,
			WRP:         WRPModeRange,
			StartSector: 0,
			EndSector:   3,
		},
	})
	if err != nil {
		t.Fatalf("ExecuteFlash failed: %v", err)
	}
	if !res.Verified || res.PagesWritten != 3 || res.SectorsErased != 1 {
		t.Fatalf("unexpected FlashResult: %+v", res)
	}
	// Verify R9 StaticBase (0x20000000 + 0x100) and PRIMASK=1 were passed properly!
	if sim.lastR9 != 0x20000100 {
		t.Fatalf("expected R9 StaticBase=0x20000100, got 0x%08X", sim.lastR9)
	}
	if sim.lastPRIMASK != 1 {
		t.Fatalf("expected PRIMASK=1 during FLM run, got %d", sim.lastPRIMASK)
	}
	// Verify Flash contents in simulated target
	gotFlash := make([]byte, len(fwData))
	for i := range gotFlash {
		gotFlash[i] = sim.mem[0x08000000+uint32(i)]
	}
	if !bytes.Equal(gotFlash, fwData) {
		t.Fatalf("programmed Flash memory mismatch")
	}
	// Verify Post-Protection set RDP=Level 1 and WRP=0..3!
	if res.PostProtection == nil || res.PostProtection.RDPLevel != 1 || !res.PostProtection.WRPActive ||
		res.PostProtection.StartSector != 0 || res.PostProtection.EndSector != 3 {
		t.Fatalf("unexpected PostProtection: %+v", res.PostProtection)
	}

	// Now test Auto-Unlock on the next ExecuteFlash run!
	res2, err := ExecuteFlash(ctx, swd, FlashOptions{
		Image:            img,
		FLM:              flm,
		EraseMode:        EraseSector,
		Verify:           true,
		AutoUnlockBefore: true,
	})
	if err != nil || !res2.Verified {
		t.Fatalf("ExecuteFlash with AutoUnlockBefore failed: %v", err)
	}
	stAfter, err := ReadProtection(ctx, swd, res2.Chip)
	if err != nil || stAfter.RDPLevel != 0 || stAfter.WRPActive {
		t.Fatalf("expected unlocked chip after AutoUnlockBefore, got %+v (err=%v)", stAfter, err)
	}

	// Test ReadTargetFlash readback into FirmwareImage & Intel HEX!
	readRes, err := ReadTargetFlash(ctx, swd, ReadOptions{
		StartAddress: 0x08000000,
		Length:       uint32(len(fwData)),
	})
	if err != nil {
		t.Fatalf("ReadTargetFlash failed: %v", err)
	}
	if readRes.Image == nil || len(readRes.Image.Segments) != 1 || !bytes.Equal(readRes.Image.Segments[0].Data, fwData) {
		t.Fatalf("ReadTargetFlash data mismatch")
	}
	if readRes.CRC32 != img.CRC32() {
		t.Fatalf("ReadTargetFlash CRC32 mismatch: got 0x%08X want 0x%08X", readRes.CRC32, img.CRC32())
	}
}

func TestRegressionNRF52NoMassEraseWhenAlreadyUnlocked(t *testing.T) {
	sim := newSimSTM32G0()
	// Configure as Nordic nRF52 (no STM32 DBGMCU IDs, FICR INFO.PART = 0x00052832 at 0x10000100)
	sim.put32(0x40015800, 0)
	sim.put32(0x10000100, 0x00052832)
	sim.put32(0x10001208, 0xFFFFFFFF) // UICR.APPROTECT = unlocked (0xFF)
	sim.put32(0x40000600, 0x00000003) // BPROT.CONFIG0 = sectors 0..1 write-protected
	sim.put32(0x4001E400, 1)          // NVMC.READY = 1

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "nRF52", Name: "nRF52832", OBKind: dap.OBKindNRF52}

	// Applying RDPModeLevel0 + WRPModeNone when APPROTECT is ALREADY unlocked MUST NOT trigger NVMC.ERASEALL!
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeNone}, nil); err != nil {
		t.Fatalf("ApplyProtection nRF52 unlocked: %v", err)
	}
	if len(sim.memWrites[0x4001E50C]) != 0 {
		t.Fatalf("nRF52 NVMC.ERASEALL must NOT fire when APPROTECT is already Level 0, got writes: %v", sim.memWrites[0x4001E50C])
	}
	if sim.get32(0x40000600) != 0 {
		t.Fatalf("expected BPROT.CONFIG0 cleared to 0, got 0x%08X", sim.get32(0x40000600))
	}

	// Now simulate APPROTECT ACTIVE (0xFFFFFF00): RDPModeLevel0 MUST trigger NVMC.ERASEALL!
	sim.put32(0x10001208, 0xFFFFFF00)
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil); err != nil {
		t.Fatalf("ApplyProtection nRF52 locked: %v", err)
	}
	if len(sim.memWrites[0x4001E50C]) == 0 {
		t.Fatalf("nRF52 NVMC.ERASEALL MUST fire when unlocking active APPROTECT")
	}
}

func TestRegressionDualBankG0EraseAndWRPValidation(t *testing.T) {
	sim := newSimSTM32G0()
	// STM32G0B1 512KB dual-bank: DevID=0x467, OPTR bit 21 DUAL_BANK=1
	sim.put32(0x40015800, 0x10000467)
	sim.g0Optr = 0xFFFFFEAA | (1 << 21)

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "STM32G0", Name: "STM32G0B1RE", DevID: 0x467, FlashSizeKB: 512, OBKind: dap.OBKindSTM32G0}

	// 1. Dual-bank G0 WRPModeAll must protect BOTH Bank 1 (WRP1AR) and Bank 2 (WRP2AR)!
	st, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeAll}, nil)
	if err != nil {
		t.Fatalf("dual-bank G0 WRPModeAll: %v", err)
	}
	if st.MaxSectorIndex != 255 {
		t.Fatalf("expected MaxSectorIndex=255 for 512KB dual-bank G0, got %d", st.MaxSectorIndex)
	}
	if sim.g0Wrp1ar != ((127<<16)|0) || sim.g0Wrp2ar != ((127<<16)|0) {
		t.Fatalf("expected both WRP1AR & WRP2AR set to 0..127, got WRP1AR=0x%08X WRP2AR=0x%08X", sim.g0Wrp1ar, sim.g0Wrp2ar)
	}

	// 2. Discontinuous 2-run mask (pages 0..1 and 4..5) must populate WRP1AR and WRP1BR WITHOUT protecting gap pages 2..3!
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeMask, ProtectMask: 0x00000033}, nil); err != nil {
		t.Fatalf("2-run mask on G0: %v", err)
	}
	if sim.g0Wrp1ar != ((1<<16)|0) || sim.g0Wrp1br != ((5<<16)|4) {
		t.Fatalf("expected WRP1AR=0..1 & WRP1BR=4..5, got 0x%08X / 0x%08X", sim.g0Wrp1ar, sim.g0Wrp1br)
	}

	// 3. Discontinuous 3-run mask MUST fail instead of silently protecting gaps!
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeMask, ProtectMask: 0x00000015}, nil); err == nil {
		t.Fatalf("expected 3-run discontinuous mask on G0 to fail")
	}

	// 4. Out-of-range sector on F4 (range:20-30 when max=11) MUST fail instead of producing mask=0!
	if _, err := rangeToBitMask(20, 30, 11); err == nil {
		t.Fatalf("expected out-of-range rangeToBitMask(20, 30, 11) to return error")
	}

	// 5. Dual-bank G0 direct EraseChip MUST assert BOTH MER1 (bit 2) and MER2 (bit 15),
	//    and Bank 2 page erase at 0x08040000 MUST assert BKER (bit 13) with PNB=0!
	sim.crWrites = nil
	bank2Img, _ := flashalgo.ParseFirmwareBytes("b2.bin", []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}, 0x08040000)
	if _, err := programDirectSTM32G0(ctx, swd, chip, FlashOptions{Image: bank2Img, EraseMode: EraseChip, Verify: false}); err != nil {
		t.Fatalf("programDirectSTM32G0 EraseChip: %v", err)
	}
	sawDualMER := false
	for _, w := range sim.crWrites {
		if (w & ((1 << 2) | (1 << 15) | (1 << 16))) == ((1 << 2) | (1 << 15) | (1 << 16)) {
			sawDualMER = true
		}
	}
	if !sawDualMER {
		t.Fatalf("expected STM32G0B1 EraseChip to write MER1|MER2|STRT, got crWrites=%x", sim.crWrites)
	}

	sim.crWrites = nil
	if _, err := programDirectSTM32G0(ctx, swd, chip, FlashOptions{Image: bank2Img, EraseMode: EraseSector, Verify: false}); err != nil {
		t.Fatalf("programDirectSTM32G0 EraseSector Bank2: %v", err)
	}
	sawBank2BKER := false
	for _, w := range sim.crWrites {
		if (w & ((1 << 1) | (1 << 13) | (1 << 16))) == ((1 << 1) | (1 << 13) | (1 << 16)) {
			if ((w >> 3) & 0x7F) == 0 {
				sawBank2BKER = true
			}
		}
	}
	if !sawBank2BKER {
		t.Fatalf("expected STM32G0B1 Bank 2 page erase at 0x08040000 to set BKER=1, PNB=0, got crWrites=%x", sim.crWrites)
	}
}

func TestRegressionH7DualBankAndOPTSRPrgPreservation(t *testing.T) {
	sim := newSimSTM32G0()
	sim.put32(0x52002018, 0)          // FLASH_OPTCR (unlocked)
	sim.put32(0x5200201C, 0x4000AA00) // FLASH_OPTSR_CUR (RDP=0xAA + live status bit 30 OPTCHANGEERR=1)
	sim.put32(0x52002020, 0x03C6AA00) // FLASH_OPTSR_PRG (clean user bits, RDP=0xAA, bit 30=0!)
	sim.put32(0x52002038, 0x000000FF) // FLASH_WPSN_CUR1R (unprotected)
	sim.put32(0x5200203C, 0x000000FF) // FLASH_WPSN_PRG1R
	sim.put32(0x52002138, 0x000000FF) // FLASH_WPSN_CUR2R (unprotected)
	sim.put32(0x5200213C, 0x000000FF) // FLASH_WPSN_PRG2R

	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "STM32H7", Name: "STM32H743VI", DevID: 0x450, FlashSizeKB: 2048, OBKind: dap.OBKindSTM32H7}

	// Clear bit 30 in simulated OPTSR_CUR so waitFlashStatus succeeds cleanly after OPTCCR clear
	sim.put32(0x5200201C, 0x0000AA00)

	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeAll}, nil); err != nil {
		t.Fatalf("ApplyProtection STM32H7 dual-bank: %v", err)
	}
	// OPTSR_PRG must preserve upper bits 0x03C6xxxx from OPTSR_PRG (NOT overwrite from OPTSR_CUR!) and only change RDP to 0x55
	gotPrg := sim.get32(0x52002020)
	if gotPrg != 0x03C65500 {
		t.Fatalf("expected OPTSR_PRG=0x03C65500 (preserving non-RDP bits), got 0x%08X", gotPrg)
	}
	// Both Bank 1 & Bank 2 WPSN_PRG must be written to 0x00 (all 16 sectors protected)!
	if sim.get32(0x5200203C) != 0x00 || sim.get32(0x5200213C) != 0x00 {
		t.Fatalf("expected both H7 Bank1/Bank2 WPSN_PRG=0x00, got 0x%08X / 0x%08X", sim.get32(0x5200203C), sim.get32(0x5200213C))
	}
}

func TestRegressionReadTargetFlashResumesRunningCoreAndSparseHexCap(t *testing.T) {
	// 1. ReadTargetFlash resumes target core if it was running before readback!
	sim := newSimSTM32G0()
	sim.halted = false
	sim.coreRegs[15] = 0x08000100 // Normal Flash PC (not RAM FLM)
	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	if _, err := ReadTargetFlash(ctx, swd, ReadOptions{StartAddress: 0x08000000, Length: 64}); err != nil {
		t.Fatalf("ReadTargetFlash: %v", err)
	}
	if sim.halted {
		t.Fatalf("expected ReadTargetFlash to resume a previously running target core, but target remained halted")
	}

	// 2. Sparse HEX page explosion guard in packSegmentsIntoPages!
	segs := make([]flashalgo.Segment, 0, maxAlignedPages+5)
	for i := 0; i < maxAlignedPages+5; i++ {
		segs = append(segs, flashalgo.Segment{
			Address: 0x08000000 + uint32(i)*1024,
			Data:    []byte{0xAA},
			Size:    1,
		})
	}
	if _, err := packSegmentsIntoPages(segs, 0x08000000, 1024, 0xFF); err == nil {
		t.Fatalf("expected sparse HEX exceeding page cap to return error")
	}
}
