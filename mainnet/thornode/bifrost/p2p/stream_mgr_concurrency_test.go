package p2p

import (
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p-core/network"
)

func streamMgrSnapshot(sm *StreamMgr, msgID string) []network.Stream {
	sm.streamLocker.RLock()
	defer sm.streamLocker.RUnlock()
	return append([]network.Stream(nil), sm.unusedStreams[msgID]...)
}

func waitForStreamMgrSignal(t *testing.T, signal <-chan struct{}, description string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", description)
	}
}

func TestStreamMgrReleaseDetachesBeforeReset(t *testing.T) {
	sm := NewStreamMgr()
	msgID := "release-detach-session"
	resetGate := make(chan struct{})
	var resetGateOnce sync.Once
	resetStarted := make(chan struct{})
	oldKnown := newTerminalCountingStream()
	oldKnown.resetStarted = resetStarted
	oldKnown.resetGate = resetGate
	oldUnknown := newTerminalCountingStream()
	newKnown := newTerminalCountingStream()
	newUnknown := newTerminalCountingStream()

	sm.AddStream(msgID, oldKnown)
	sm.AddStream(StreamUnknown, oldUnknown)
	releaseDone := make(chan struct{})
	go func() {
		sm.ReleaseStream(msgID)
		close(releaseDone)
	}()
	t.Cleanup(func() {
		resetGateOnce.Do(func() { close(resetGate) })
		select {
		case <-releaseDone:
		case <-time.After(2 * time.Second):
		}
	})

	waitForStreamMgrSignal(t, resetStarted, "detached stream reset")
	addDone := make(chan struct{})
	go func() {
		sm.AddStream(msgID, newKnown)
		sm.AddStream(StreamUnknown, newUnknown)
		close(addDone)
	}()
	waitForStreamMgrSignal(t, addDone, "new streams to be added while reset is blocked")

	resetGateOnce.Do(func() { close(resetGate) })
	waitForStreamMgrSignal(t, releaseDone, "stream release")

	known := streamMgrSnapshot(sm, msgID)
	if len(known) != 1 || known[0] != newKnown {
		t.Fatalf("new ceremony stream was not retained: %v", known)
	}
	unknown := streamMgrSnapshot(sm, StreamUnknown)
	if len(unknown) != 1 || unknown[0] != newUnknown {
		t.Fatalf("new unknown stream was not retained: %v", unknown)
	}
	if oldKnown.resetCount.Load() != 1 || oldUnknown.resetCount.Load() != 1 {
		t.Fatalf("detached stream reset counts known=%d unknown=%d", oldKnown.resetCount.Load(), oldUnknown.resetCount.Load())
	}
	if newKnown.resetCount.Load() != 0 || newUnknown.resetCount.Load() != 0 {
		t.Fatal("streams added after detachment were reset by the old release")
	}

	sm.ReleaseStream(msgID)
	if newKnown.resetCount.Load() != 1 || newUnknown.resetCount.Load() != 1 {
		t.Fatal("new streams were not retained for the next release")
	}
	if got := parkedStreamCount(sm); got != 0 {
		t.Fatalf("release left %d streams retained", got)
	}
}
