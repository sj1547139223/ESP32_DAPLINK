package dap

import (
	"bytes"
	"encoding/binary"
	"os"
	"strconv"
	"testing"
	"time"
)

// Set DAPLINK_TEST_DPIDR to "absent" with no target, or the expected ID (0x...)
// with a target. Only the probe and the SWD debug port are accessed.
func TestWinUSBIdentification(t *testing.T) {
	want := os.Getenv("DAPLINK_TEST_DPIDR")
	if want == "" {
		t.Skip("requires a dedicated ESP32-S3 USB probe")
	}
	id, err := strconv.ParseUint(want, 0, 32)
	if want != "absent" && (err != nil || id&1 == 0) {
		t.Fatal("invalid expected DPIDR")
	}
	paths, err := enumDeviceInterfacePaths(&guidCMSISDAPv2)
	if err != nil || len(paths) != 1 {
		t.Fatalf("need one WinUSB probe, found %d: %v", len(paths), err)
	}
	// Leave time to consume even a late response before closing the handle.
	tr, err := openWinUSBPath(paths[0], 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	exec := func(cmd []byte) []byte {
		t.Helper()
		resp, err := tr.ExecDAP(t.Context(), cmd)
		if err != nil || len(resp) < 2 || resp[0] != cmd[0] {
			t.Fatalf("command %02x, response %x, error %v", cmd[0], resp, err)
		}
		return resp
	}
	if string(exec([]byte{CmdInfo, 2})[2:]) != "ESP32S3 CMSIS-DAP (USB)" {
		t.Fatal("unexpected probe")
	}
	if exec([]byte{CmdConnect, PortSWD})[1] != PortSWD {
		t.Fatal("SWD unavailable")
	}
	defer tr.ExecDAP(t.Context(), []byte{CmdDisconnect})
	if exec([]byte{CmdSWDConfigure, 0})[1] != 0 {
		t.Fatal("SWD configuration failed")
	}
	clock := []byte{CmdSWJClock, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(clock[1:], 10000000)
	if exec(clock)[1] != 0 {
		t.Fatal("clock request failed")
	}
	line := []byte{CmdSWJSequence, 152, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0x9e, 0xe7, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0}
	for _, cmd := range [][]byte{{CmdTransfer, 0, 1, ReqRead}, {CmdTransferBlock, 0, 1, 0, ReqRead}} {
		var worst time.Duration
		for range 3 {
			if exec(line)[1] != 0 {
				t.Fatal("SWJ switch failed")
			}
			start := time.Now()
			resp := exec(cmd)
			worst = max(worst, time.Since(start))
			expected := make([]byte, len(cmd)-1)
			expected[0] = cmd[0]
			if want == "absent" {
				expected[len(expected)-1] = 4
			} else {
				expected[1], expected[len(expected)-1] = 1, 1
				expected = binary.LittleEndian.AppendUint32(expected, uint32(id))
			}
			if !bytes.Equal(resp, expected) {
				t.Fatalf("DPIDR response %x, expected %x", resp, expected)
			}
			if !bytes.Equal(exec([]byte{1, 0, 0}), []byte{1, 0}) {
				t.Fatal("unexpected HostStatus response")
			}
		}
		t.Logf("command %02x worst latency %v", cmd[0], worst)
		if worst >= time.Second {
			t.Errorf("command %02x exceeded the one-second host timeout", cmd[0])
		}
	}
}
