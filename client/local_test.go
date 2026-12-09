package client

import (
	"testing"

	"ehang.io/nps/lib/config"
)

func testCfg() *config.CommonConfig        { return &config.CommonConfig{Server: "127.0.0.1:1", Tp: "tcp"} }
func testLocalServer() *config.LocalServer { return &config.LocalServer{Password: "irrelevant"} }

// resetCycleState puts the package-level cycle bookkeeping back to its zero
// value so one test's state cannot leak into another's. Unlike the old
// design, this is the only state left at package level: each p2pSession
// carries its own (p2p_session_test.go needs no equivalent reset at all).
func resetCycleState(t *testing.T) {
	t.Cleanup(func() {
		lock.Lock()
		LocalServer = nil
		fileServer = nil
		p2pSessions = nil
		cycleCtx, cycleCancel = nil, nil
		lock.Unlock()
	})
}

// registerP2PSession must track what it starts, and derive every session
// registered in between two CloseLocalServer calls from the same parent
// context (each still gets its own child, so one session's own Close does
// not cancel another's), so cancelling that parent ends all of them
// together.
func TestRegisterP2PSessionSharesOneContextPerCycle(t *testing.T) {
	resetCycleState(t)

	cfg := testCfg()
	a := registerP2PSession(cfg, testLocalServer())
	b := registerP2PSession(cfg, testLocalServer())

	lock.Lock()
	n := len(p2pSessions)
	lock.Unlock()
	if n != 2 {
		t.Errorf("got %d tracked sessions, want 2", n)
	}

	a.Close()
	if b.ctx.Err() != nil {
		t.Error("one session's own Close cancelled a sibling registered in the same cycle")
	}

	CloseLocalServer()

	if a.ctx.Err() == nil || b.ctx.Err() == nil {
		t.Error("CloseLocalServer did not cancel a session registered this cycle")
	}
	lock.Lock()
	n = len(p2pSessions)
	lock.Unlock()
	if n != 0 {
		t.Errorf("CloseLocalServer left %d sessions tracked, want 0", n)
	}
}

// A cycle after CloseLocalServer must not share a context with the one
// before it: that would mean a session from the new cycle is cancelled by
// time the old one is torn down.
func TestCloseLocalServerStartsAFreshContextForTheNextCycle(t *testing.T) {
	resetCycleState(t)

	first := registerP2PSession(testCfg(), testLocalServer())
	CloseLocalServer()
	second := registerP2PSession(testCfg(), testLocalServer())
	t.Cleanup(second.Close)

	if first.ctx == second.ctx {
		t.Error("the next cycle reused the previous cycle's context")
	}
	if second.ctx.Err() != nil {
		t.Error("the new cycle's context was already done")
	}
}
