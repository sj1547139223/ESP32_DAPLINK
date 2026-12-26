package flasher

import (
	"context"
	"testing"

	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/dap"
	"github.com/sj1547139223/esp32-daplink/pc-dap-usb/internal/flashalgo"
)

func TestFlashLayouts(t *testing.T) {
	f4 := []struct {
		devID    uint16
		sizeKB   uint32
		optcr    uint32
		f7       bool
		bits     uint32
		dualBank bool
	}{
		{0x449, 1024, 0, true, 8, false},
		{0x451, 2048, 0, true, 12, false},
		{0x451, 1024, 0, true, 8, false},
		{0x452, 512, 0, true, 8, false},
		{0x463, 1536, 0, false, 15, false},
		{0x419, 2048, 0, false, 12, true},
		{0x419, 1024, 0, false, 12, false},
		{0x419, 1024, f4OptcrDB1M, false, 12, true},
		{0x413, 1024, 0, false, 12, false},
	}
	for _, c := range f4 {
		l := stm32F4Layout(dap.TargetChipInfo{DevID: c.devID, FlashSizeKB: c.sizeKB}, c.optcr)
		if l.isF7 != c.f7 || l.bits != c.bits || l.dualBank != c.dualBank {
			t.Errorf("F4 layout dev=0x%03X size=%d optcr=0x%08X: got %+v", c.devID, c.sizeKB, c.optcr, l)
		}
	}

	g4 := []struct {
		devID               uint16
		sizeKB, optr        uint32
		dual                bool
		pageKB, pages, mask uint32
		allWRP              bool
	}{
		{0x469, 512, 1 << 22, true, 2, 128, 127, false},
		{0x469, 512, 0, false, 4, 128, 127, true},
		{0x470, 2048, 1 << 22, true, 4, 256, 255, false},
		{0x470, 2048, 0, false, 8, 256, 255, true},
		{0x467, 512, 0, false, 2, 256, 255, false},
		{0x467, 512, 1 << 21, true, 2, 128, 127, false},
		{0x466, 64, 0, false, 2, 32, 31, false},
	}
	for _, c := range g4 {
		g := g0g4BankGeometry(dap.TargetChipInfo{DevID: c.devID, FlashSizeKB: c.sizeKB}, c.optr)
		if g.dualBank != c.dual || g.pageKB != c.pageKB || g.pagesPerBank != c.pages || g.fieldMask != c.mask || g.allWRP != c.allWRP {
			t.Errorf("G0/G4/L4 geometry dev=0x%03X optr=0x%08X: got %+v", c.devID, c.optr, g)
		}
	}

	h7a := stm32H7Layout(dap.TargetChipInfo{DevID: 0x480, FlashSizeKB: 2048})
	if !h7a.dualBank || h7a.bitsPerBank != 16 || h7a.wpsnPerBit != 2 || h7a.wpsnMask() != 0xFFFFFFFF {
		t.Errorf("H7A3 layout: %+v", h7a)
	}
	if v := h7a.wpsnValue(0xFFFFFFFF, 0x3); v != 0xFFFFFFF0 || h7a.protectedBits(v) != 0x3 {
		t.Errorf("H7A3 WPSN round trip: 0x%08X", v)
	}
	if l := stm32H7Layout(dap.TargetChipInfo{DevID: 0x450, FlashSizeKB: 2048}); !l.dualBank || l.bitsPerBank != 8 {
		t.Errorf("H743 layout: %+v", l)
	}
	if l := stm32H7Layout(dap.TargetChipInfo{DevID: 0x483, FlashSizeKB: 1024}); l.dualBank || l.bitsPerBank != 8 {
		t.Errorf("H723 layout: %+v", l)
	}
}

func TestCheckChipSelection(t *testing.T) {
	st := func(family, name string) *dap.TargetChipInfo {
		return &dap.TargetChipInfo{Vendor: "STMicroelectronics", Family: family, Name: name}
	}
	f7 := dap.TargetChipInfo{Family: "STM32F7", Name: "STM32F746", DevID: 0x449}
	if err := checkChipSelection(f7, st("STM32F7", "STM32F767ZI")); err != nil {
		t.Errorf("same F7 layout rejected: %v", err)
	}
	if err := checkChipSelection(f7, st("STM32F7", "STM32F722ZE")); err == nil {
		t.Error("F72x preset accepted on F74x silicon")
	}
	if err := checkChipSelection(dap.TargetChipInfo{Family: "STM32F1", DevID: 0x410}, st("STM32F4", "STM32F407VG")); err == nil {
		t.Error("F4 preset accepted on F1 silicon")
	}
	if err := checkChipSelection(f7, &dap.TargetChipInfo{Vendor: "GigaDevice", Family: "GD32F30x"}); err != nil {
		t.Errorf("clone preset judged: %v", err)
	}
}

func TestProtectionMismatch(t *testing.T) {
	chip := dap.TargetChipInfo{OBKind: dap.OBKindSTM32F4}
	if protectionMismatch(chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, &ProtectionStatus{RDPLevel: 1}) == "" {
		t.Error("RDP still set was not reported")
	}
	if protectionMismatch(chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeAll}, &ProtectionStatus{}) == "" {
		t.Error("missing write protection was not reported")
	}
	if m := protectionMismatch(chip, ProtectionPatch{RDP: RDPModeLevel1, WRP: WRPModeNone}, &ProtectionStatus{RDPLevel: 1}); m != "" {
		t.Errorf("matching read-back reported: %s", m)
	}
}

// Cancelling after the option bytes are unlocked must not abandon the write half way.
func TestProtectionWriteIgnoresCancellation(t *testing.T) {
	sim := newSimSTM32G0()
	swd := dap.NewClient(sim)
	_, _ = swd.ConnectSWD(context.Background(), 2_000_000)
	chip := dap.TargetChipInfo{Family: "STM32G0", Name: "STM32G030F6", DevID: 0x466, FlashSizeKB: 32, OBKind: dap.OBKindSTM32G0}
	patch := ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeAll}

	ctx, cancel := context.WithCancel(context.Background())
	sim.onWrite = func(addr, _ uint32) {
		if addr == 0x4002200C {
			cancel()
		}
	}
	if _, err := ApplyProtection(ctx, swd, chip, patch, nil); err != nil {
		t.Fatalf("cancel during write: %v", err)
	}
	if sim.g0Wrp1ar != 15<<16 {
		t.Fatalf("WRP1AR not written: 0x%08X", sim.g0Wrp1ar)
	}

	sim.memWrites = map[uint32][]uint32{}
	if _, err := ApplyProtection(ctx, swd, chip, patch, nil); err == nil || len(sim.memWrites) != 0 {
		t.Fatalf("an already cancelled request must not write, err=%v writes=%v", err, sim.memWrites)
	}
}

func TestPY32OptionWriteTrigger(t *testing.T) {
	sim := newSimSTM32G0()
	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "PY32F0", Name: "PY32F003", OBKind: dap.OBKindPY32F0}
	if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeAll}, nil); err != nil {
		t.Fatalf("PY32 apply: %v", err)
	}
	if w := sim.memWrites[0x40022080]; len(w) != 1 || w[0] != 0xFF {
		t.Fatalf("expected the option programming trigger write, got %v", w)
	}
}

func TestG0SingleBankHighPageErase(t *testing.T) {
	sim := newSimSTM32G0()
	sim.put32(0x40015800, 0x10000467)
	sim.g0Optr &^= 1 << 21 // DUAL_BANK=0
	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)
	chip := dap.TargetChipInfo{Family: "STM32G0", Name: "STM32G0B1RE", DevID: 0x467, FlashSizeKB: 512, OBKind: dap.OBKindSTM32G0}
	img, _ := flashalgo.ParseFirmwareBytes("hi.bin", []byte{1, 2, 3, 4, 5, 6, 7, 8}, 0x08000000+200*2048)
	if _, err := programDirectSTM32G0(ctx, swd, chip, FlashOptions{Image: img, EraseMode: EraseSector}); err != nil {
		t.Fatalf("erase page 200: %v", err)
	}
	for _, w := range sim.crWrites {
		if w&(1<<1) != 0 && (w>>3)&0x3FF == 200 && w&(1<<13) == 0 {
			return
		}
	}
	t.Fatalf("expected PER with PNB=200, got %x", sim.crWrites)
}

func TestNRF52LockedRecovery(t *testing.T) {
	for _, c := range []struct {
		name     string
		variant  uint32
		wantUICR uint32
	}{
		{"hardened AAG0", 0x41414730, 0xFFFFFF5A},
		{"legacy AAE0", 0x41414530, 0xFFFFFFFF},
	} {
		sim := newSimSTM32G0()
		sim.ctrlAP, sim.nrfLocked = true, true
		sim.put32(0x40015800, 0)
		sim.put32(dap.NRF52FICRPartAddr, 0x52832)
		sim.put32(dap.NRF52FICRVariantAddr, c.variant)
		sim.put32(dap.NRF52UICRAPProtect, 0xFFFFFF00)
		sim.put32(0x4001E400, 1)
		swd := dap.NewClient(sim)
		ctx := context.Background()
		_, _ = swd.ConnectSWD(ctx, 2_000_000)

		chip, err := swd.IdentifyTarget(ctx)
		if err != nil || chip.OBKind != dap.OBKindNRF52 {
			t.Fatalf("%s: locked nRF52 not identified: %+v %v", c.name, chip, err)
		}
		st, err := ReadProtection(ctx, swd, chip)
		if err != nil || !st.RDPActive {
			t.Fatalf("%s: locked state not reported: %+v %v", c.name, st, err)
		}
		if _, err := ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeKeep, WRP: WRPModeNone}, nil); err == nil || len(sim.ctrlAPWrites) != 0 {
			t.Fatalf("%s: a locked chip must not be erased without an unlock request", c.name)
		}
		st, err = ApplyProtection(ctx, swd, chip, ProtectionPatch{RDP: RDPModeLevel0, WRP: WRPModeKeep}, nil)
		if err != nil {
			t.Fatalf("%s: unlock: %v", c.name, err)
		}
		if st.RDPActive || st.Mismatch != "" {
			t.Fatalf("%s: still protected: %+v", c.name, st)
		}
		if got := sim.get32(dap.NRF52UICRAPProtect); got != c.wantUICR {
			t.Fatalf("%s: UICR.APPROTECT=0x%08X want 0x%08X", c.name, got, c.wantUICR)
		}
		if len(sim.memWrites[0x4001E50C]) != 0 {
			t.Fatalf("%s: NVMC.ERASEALL not expected after CTRL-AP erase", c.name)
		}
	}
}

func TestRegressionReadAtAddressZeroIsNotReplacedByChipBase(t *testing.T) {
	sim := newSimSTM32G0()
	for i := uint32(0); i < 4; i++ {
		sim.mem[i] = byte(0x11 + i)
		sim.mem[0x08000000+i] = byte(0xA1 + i)
	}
	swd := dap.NewClient(sim)
	ctx := context.Background()
	_, _ = swd.ConnectSWD(ctx, 2_000_000)

	for _, c := range []struct {
		set  bool
		addr uint32
		data byte
	}{{true, 0x00000000, 0x11}, {false, 0x08000000, 0xA1}} {
		res, err := ReadTargetFlash(ctx, swd, ReadOptions{StartSet: c.set, Length: 4})
		if err != nil {
			t.Fatalf("set=%v: %v", c.set, err)
		}
		if res.Image.LowestAddress != c.addr || res.Image.Segments[0].Data[0] != c.data {
			t.Fatalf("set=%v: read 0x%08X first byte 0x%02X, want 0x%08X 0x%02X",
				c.set, res.Image.LowestAddress, res.Image.Segments[0].Data[0], c.addr, c.data)
		}
	}
}
