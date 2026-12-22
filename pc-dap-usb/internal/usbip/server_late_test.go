package usbip

import (
	"bytes"
	"context"
	"testing"
)

type slowBackend struct {
	*fakeBackend
	responses map[byte]chan []byte
}

type slowPending chan []byte

func (p slowPending) Wait(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case resp := <-p:
		return resp, nil
	}
}

func (b *slowBackend) SubmitDAPBatch(_ context.Context, cmds [][]byte) ([]PendingDAPResult, error) {
	out := make([]PendingDAPResult, len(cmds))
	for i, cmd := range cmds {
		out[i] = slowPending(b.responses[cmd[0]])
	}
	return out, nil
}

func newSlowBackend(ids ...byte) *slowBackend {
	b := &slowBackend{newFakeBackend(), map[byte]chan []byte{}}
	for _, id := range ids {
		b.responses[id] = make(chan []byte, 1)
	}
	return b
}

// A debugger that times out a read and moves on must not be handed the late
// response as the answer to its next command.
func TestLateResponseIsNotDeliveredToTheNextCommand(t *testing.T) {
	b := newSlowBackend(5, 6, 8)
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, false, ""), b, nil))

	sendSubmit(t, c, 1, DirOut, 1, 2, [8]byte{}, []byte{5, 1})
	expectSubmit(t, c, 1, StatusOK, 2, false)
	sendSubmit(t, c, 2, DirIn, 1, 512, [8]byte{}, nil)
	expectUnlink(t, c, 3, 2, StatusECONNRESET)

	sendSubmit(t, c, 4, DirOut, 1, 2, [8]byte{}, []byte{6, 2})
	expectSubmit(t, c, 4, StatusOK, 2, false)
	b.responses[5] <- []byte{5, 0xAA}
	sendSubmit(t, c, 5, DirIn, 1, 512, [8]byte{}, nil)
	b.responses[6] <- []byte{6, 0xBB}
	if got := expectSubmit(t, c, 5, StatusOK, 2, true); !bytes.Equal(got, []byte{6, 0xBB}) {
		t.Fatalf("second command received %x", got)
	}

	sendSubmit(t, c, 6, DirOut, 1, 2, [8]byte{}, []byte{8, 3})
	expectSubmit(t, c, 6, StatusOK, 2, false)
	b.responses[8] <- []byte{8, 0xCC}
	sendSubmit(t, c, 7, DirIn, 1, 512, [8]byte{}, nil)
	if got := expectSubmit(t, c, 7, StatusOK, 2, true); !bytes.Equal(got, []byte{8, 0xCC}) {
		t.Fatalf("third command received %x", got)
	}
}

// Cancelling a read and reading again without a new command keeps the response.
func TestRetriedReadStillGetsItsResponse(t *testing.T) {
	b := newSlowBackend(5, 6)
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, false, ""), b, nil))

	sendSubmit(t, c, 1, DirOut, 1, 2, [8]byte{}, []byte{5, 1})
	expectSubmit(t, c, 1, StatusOK, 2, false)
	sendSubmit(t, c, 2, DirIn, 1, 512, [8]byte{}, nil)
	expectUnlink(t, c, 3, 2, StatusECONNRESET)
	sendSubmit(t, c, 4, DirIn, 1, 512, [8]byte{}, nil)
	b.responses[5] <- []byte{5, 0xAA}
	if got := expectSubmit(t, c, 4, StatusOK, 2, true); !bytes.Equal(got, []byte{5, 0xAA}) {
		t.Fatalf("retried read received %x", got)
	}

	sendSubmit(t, c, 5, DirOut, 1, 2, [8]byte{}, []byte{6, 2})
	expectSubmit(t, c, 5, StatusOK, 2, false)
	b.responses[6] <- []byte{6, 0xBB}
	sendSubmit(t, c, 6, DirIn, 1, 512, [8]byte{}, nil)
	if got := expectSubmit(t, c, 6, StatusOK, 2, true); !bytes.Equal(got, []byte{6, 0xBB}) {
		t.Fatalf("next command received %x", got)
	}
}

// Cancelling several queued reads abandons one response per read.
func TestAllCancelledReadsAreAbandoned(t *testing.T) {
	b := newSlowBackend(5, 6, 8)
	c := importTestDevice(t, NewServer(BuildDeviceProfile(ModeWinUSB, false, ""), b, nil))

	sendSubmit(t, c, 1, DirOut, 1, 2, [8]byte{}, []byte{5, 1})
	expectSubmit(t, c, 1, StatusOK, 2, false)
	sendSubmit(t, c, 2, DirOut, 1, 2, [8]byte{}, []byte{6, 2})
	expectSubmit(t, c, 2, StatusOK, 2, false)
	sendSubmit(t, c, 3, DirIn, 1, 512, [8]byte{}, nil)
	sendSubmit(t, c, 4, DirIn, 1, 512, [8]byte{}, nil)
	expectUnlink(t, c, 5, 3, StatusECONNRESET)
	expectUnlink(t, c, 6, 4, StatusECONNRESET)

	sendSubmit(t, c, 7, DirOut, 1, 2, [8]byte{}, []byte{8, 3})
	expectSubmit(t, c, 7, StatusOK, 2, false)
	b.responses[5] <- []byte{5, 0xAA}
	b.responses[6] <- []byte{6, 0xBB}
	sendSubmit(t, c, 8, DirIn, 1, 512, [8]byte{}, nil)
	b.responses[8] <- []byte{8, 0xCC}
	if got := expectSubmit(t, c, 8, StatusOK, 2, true); !bytes.Equal(got, []byte{8, 0xCC}) {
		t.Fatalf("command after two abandoned reads received %x", got)
	}
}
