package client

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"ehang.io/nps-mux"
	"ehang.io/nps/lib/config"
)

// Every test here builds its own *p2pSession and touches no package-level
// state: unlike the old global-variable design, one test's session cannot
// leak into another's, so there is nothing to reset between them.

func TestP2PSessionIsDeadWithNothingPublished(t *testing.T) {
	s := &p2pSession{}
	if !s.Dead() {
		t.Error("a session with no mux is not dead")
	}
}

func TestP2PSessionPublishMakesItAlive(t *testing.T) {
	s := &p2pSession{}
	c1, c2 := net.Pipe()
	defer c2.Close()
	m := nps_mux.NewMux(c1, "tcp", 1)
	t.Cleanup(func() { m.Close() })

	s.tryPublish(m)

	if s.Dead() {
		t.Error("a published session reports dead")
	}
}

// publish must not just overwrite an existing session: a config with more
// than one p2p LocalServer used to share one global session, where the
// second to rebuild would leak the first's mux goroutines and socket. Each
// LocalServer now gets its own *p2pSession, but publish still has to behave
// if it is ever called twice.
func TestP2PSessionPublishClosesTheOneItReplaces(t *testing.T) {
	s := &p2pSession{}
	c1, c2 := net.Pipe()
	defer c2.Close()
	first := nps_mux.NewMux(c1, "tcp", 1)
	s.tryPublish(first)

	c3, c4 := net.Pipe()
	defer c4.Close()
	second := nps_mux.NewMux(c3, "tcp", 1)
	t.Cleanup(func() { second.Close() })
	s.tryPublish(second)

	if !first.IsClosed() {
		t.Error("the replaced session's mux was not closed: leaked")
	}
	if s.mux != second {
		t.Error("the replacement was not published")
	}
}

// newUdpConn's dial and handshake have no deadline, so Close can run while
// one is still in flight; when it finally finishes, tryPublish must discard
// what it built rather than resurrect a session paired against a
// connection the server has by then forgotten, and must close what it
// discards rather than leak it. Checking ctx.Err() here instead of an actual
// Close() would race Close's own cancel()-then-read-mux sequence (ctx.Err()
// turns true before Close takes the lock), so this specifically goes
// through Close, not just cancel(), to pin the order that mattered.
func TestP2PSessionTryPublishDiscardsAfterClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &p2pSession{ctx: ctx, cancel: cancel}
	s.Close() // as if the reconnect's teardown ran first

	c1, c2 := net.Pipe()
	defer c2.Close()
	m := nps_mux.NewMux(c1, "tcp", 1)

	if s.tryPublish(m) {
		t.Error("published a session into an already-closed one")
	}
	if !m.IsClosed() {
		t.Error("the discarded session's mux was not closed")
	}
	if s.mux != nil {
		t.Error("a discarded session ended up published anyway")
	}
}

// Close and a straggling tryPublish can genuinely run concurrently: an
// ordinary reconnect racing a rebuild dial that has no deadline. Whichever
// wins, the mux tryPublish was handed must end up closed -- published and
// then closed by Close, or discarded by tryPublish -- never orphaned alive
// with nothing left that will ever close it.
func TestP2PSessionCloseRacingTryPublishNeverOrphansTheMux(t *testing.T) {
	for i := 0; i < 200; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		s := &p2pSession{ctx: ctx, cancel: cancel}
		c1, c2 := net.Pipe()
		m := nps_mux.NewMux(c1, "tcp", 1)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); s.Close() }()
		go func() { defer wg.Done(); s.tryPublish(m) }()
		wg.Wait()

		closed := m.IsClosed()
		c2.Close()
		if !closed {
			t.Fatalf("iteration %d: the mux was orphaned: neither published-then-closed nor discarded", i)
		}
	}
}

// The matching case: still live, so it must publish.
func TestP2PSessionTryPublishPublishesWhileLive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &p2pSession{ctx: ctx, cancel: cancel}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	m := nps_mux.NewMux(c1, "tcp", 1)
	t.Cleanup(func() { m.Close() })

	if !s.tryPublish(m) {
		t.Error("did not publish a session built while its context was still live")
	}
	if s.mux != m {
		t.Error("the session was not published")
	}
}

// SendLinkInfo must not treat a failed NewConn as proof the mux is dead:
// nps-mux's Mux.NewConn can fail with the mux itself still healthy (the
// peer refusing one stream, or timing out waiting for its ack), and tearing
// the whole session down over that would force a full UDP hole-punch
// rebuild where the old design just let the next attempt retry on the same
// mux. monitor's own IsClosed check is what actually detects a dead mux.
func TestP2PSessionSendLinkInfoFailureDoesNotTearDownTheMux(t *testing.T) {
	s := &p2pSession{}
	c1, c2 := net.Pipe()
	defer c2.Close()
	m := nps_mux.NewMux(c1, "tcp", 1)
	t.Cleanup(func() { m.Close() })
	s.tryPublish(m)

	m.Close() // simulate NewConn's "the mux has closed" error path directly
	if _, err := s.SendLinkInfo(0, nil, nil); err == nil {
		t.Error("SendLinkInfo on a closed mux should still report an error")
	}
	if s.mux != m {
		t.Error("SendLinkInfo tore down the session itself instead of leaving that to monitor")
	}
}

func TestP2PSessionSendLinkInfoWithNoSession(t *testing.T) {
	s := &p2pSession{}
	if _, err := s.SendLinkInfo(0, nil, nil); err != errNoP2PSession {
		t.Errorf("got %v, want errNoP2PSession", err)
	}
}

// rebuild must give up, not hang, against a server that is never reachable,
// and must not even try once the session is already done.
func TestP2PSessionRebuildGivesUpAgainstAnUnreachableServer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &p2pSession{
		cfg: &config.CommonConfig{Server: "127.0.0.1:1", Tp: "tcp"},
		l:   &config.LocalServer{Password: "irrelevant"},
		ctx: ctx, cancel: cancel,
	}
	s.rebuild() // nothing listens at 127.0.0.1:1; every attempt fails fast
	if !s.Dead() {
		t.Error("got a session from a server that was never dialable")
	}
}

func TestP2PSessionRebuildDoesNothingOnceCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &p2pSession{
		cfg: &config.CommonConfig{Server: "127.0.0.1:1", Tp: "tcp"},
		l:   &config.LocalServer{Password: "irrelevant"},
		ctx: ctx, cancel: cancel,
	}
	s.rebuild() // must return immediately, no dial attempted
	if !s.Dead() {
		t.Error("a cancelled session is not dead")
	}
}

// The monitor goroutine (started by startP2PSession, or driven directly
// here) must notice a dead session on its own, with no new local
// connection needed to trip over it, and must stop promptly once the
// session's context is cancelled.
func TestP2PSessionMonitorRebuildsAndStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := &p2pSession{
		cfg: &config.CommonConfig{Server: "127.0.0.1:1", Tp: "tcp"},
		l:   &config.LocalServer{Password: "irrelevant"},
		ctx: ctx, cancel: cancel,
	}
	done := make(chan struct{})
	go func() {
		s.monitor()
		close(done)
	}()

	time.Sleep(1200 * time.Millisecond) // past the monitor's first 1s tick
	if !s.Dead() {
		t.Error("got a session from a server that was never dialable")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("monitor did not stop after its context was cancelled")
	}
}

func TestStartP2PSessionStopsWhenItsParentIsCancelled(t *testing.T) {
	parent, parentCancel := context.WithCancel(context.Background())
	s := startP2PSession(parent, &config.CommonConfig{Server: "127.0.0.1:1", Tp: "tcp"}, &config.LocalServer{Password: "x"})

	parentCancel()
	deadline := time.Now().Add(3 * time.Second)
	for s.ctx.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the session's own context was not cancelled by its parent's")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
