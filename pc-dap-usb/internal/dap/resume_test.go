package dap

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func TestPreserveRunStateAcrossNestedReadAndCancel(t *testing.T) {
	for _, halted := range []bool{false, true} {
		probe := newMockTarget(512, 8)
		probe.halted = halted
		client := NewClient(probe)
		ctx, cancel := context.WithCancel(context.Background())
		restore := client.PreserveRunState(ctx)
		if err := client.Halt(ctx); err != nil {
			cancel()
			t.Fatal(err)
		}
		inner := client.PreserveRunState(ctx)
		cancel()
		inner()
		if probe.resumes != 0 {
			t.Fatal("inner read resumed a halted target")
		}
		restore()
		if (halted && probe.resumes != 0) || (!halted && probe.resumes != 1) {
			t.Fatalf("initially halted=%v resumes=%d", halted, probe.resumes)
		}
	}
}

type lostResumeReply struct {
	*mockTarget
	fault bool
}

func (m *lostResumeReply) ExecDAP(ctx context.Context, cmd []byte) ([]byte, error) {
	before := m.resumes
	resp, err := m.mockTarget.ExecDAP(ctx, cmd)
	if before == 0 && m.resumes == 1 {
		if m.fault {
			return []byte{CmdTransfer, cmd[2], 0x04}, nil
		}
		return nil, io.ErrUnexpectedEOF
	}
	return resp, err
}

func TestUnconfirmedFlashCallIsNotRunAgain(t *testing.T) {
	for _, fault := range []bool{false, true} {
		probe := &lostResumeReply{mockTarget: newMockTarget(512, 8), fault: fault}
		client := NewClient(probe)
		ctx := context.Background()
		if _, err := client.ConnectSWD(ctx, 2_000_000); err != nil {
			t.Fatal(err)
		}
		_, err := client.CallRAMFunction(ctx, 0x20000008, 0x200001A0, 0x200005A8, 0x20000188, 100, 23, 0, 0, time.Second)
		if err == nil || probe.resumes != 1 || probe.coreRegs[0] != 123 {
			t.Fatalf("fault=%t resumes=%d R0=%d err=%v", fault, probe.resumes, probe.coreRegs[0], err)
		}
		if fault && !IsFault(err) || !fault && !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("missing cause (fault=%t): %v", fault, err)
		}
	}
}
