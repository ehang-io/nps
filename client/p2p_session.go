package client

import (
	"context"
	"errors"
	"net"
	"sync"
	"time"

	"ehang.io/nps-mux"
	"ehang.io/nps/lib/bridgetls"
	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/config"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/crypt"
	"ehang.io/nps/lib/file"
	"ehang.io/nps/lib/version"
	"github.com/astaxie/beego/logs"
	"github.com/xtaci/kcp-go"
)

// errNoP2PSession is what SendLinkInfo returns when nothing has ever been
// dialed yet, or the dial is still in progress: the caller falling back to a
// secret-relayed connection, not retrying, is the right response to either.
var errNoP2PSession = errors.New("no p2p session")

// p2pSession is one LocalServer entry's p2p link to its provider: the
// UDP/KCP transport wrapped in a mux, and (via SendLinkInfo) a
// server/proxy.NetBridge that opens streams on it. Its mutex guards only its
// own one field, shared with no other module, and its context is cancelled
// exactly once by Close -- no generation counter is needed to tell a
// straggler dial from an old cycle to discard what it built: it simply
// finds its own ctx already done.
//
// Each LocalServer entry gets its own instance (registerP2PSession in
// local.go), rather than every "p2p"/"p2ps"/"p2pt" entry in the config
// sharing one: different entries carry different passwords, so they are
// different tunnels to different providers in the first place.
type p2pSession struct {
	cfg *config.CommonConfig
	l   *config.LocalServer

	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.RWMutex
	closed bool         // set once, under mu, by Close
	mux    *nps_mux.Mux // nil while down. Closing it also closes the conn it
	// was built on (nps-mux/mux.go's Close), so that conn is not kept here
	// too: a second field that must always move in lockstep with this one
	// is a second way for the two to drift.
}

// startP2PSession starts a session and its monitor goroutine. parent is the
// context for the connection cycle this session belongs to: cancelling it
// (on a reconnect) stops the session as surely as calling Close directly.
func startP2PSession(parent context.Context, cfg *config.CommonConfig, l *config.LocalServer) *p2pSession {
	ctx, cancel := context.WithCancel(parent)
	s := &p2pSession{cfg: cfg, l: l, ctx: ctx, cancel: cancel}
	go s.monitor()
	return s
}

// Close ends the session for good: its monitor goroutine returns, whatever
// mux it currently has is closed, and tryPublish refuses anything a dial
// still in flight (dial has no deadline) hands it afterwards, however late.
func (s *p2pSession) Close() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	m := s.mux
	s.mux = nil
	s.mu.Unlock()
	if m != nil {
		m.Close()
	}
}

// Dead reports whether this session currently has nothing usable, for a
// caller that wants to fail over (the plain "p2p" local listener falls back
// to a secret-relayed connection) rather than try and wait out a failure.
func (s *p2pSession) Dead() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dead()
}

func (s *p2pSession) dead() bool {
	return s.mux == nil || s.mux.IsClosed()
}

// monitor is this session's whole lifecycle: watch for the mux going quiet
// on its own, and rebuild without waiting for some new local connection to
// trip over it.
func (s *p2pSession) monitor() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.mu.RLock()
			dead := s.dead()
			s.mu.RUnlock()
			if dead {
				s.rebuild()
			}
		}
	}
}

// rebuild tries up to 10 times to dial a fresh session, checking ctx between
// attempts.
func (s *p2pSession) rebuild() {
	for i := 0; i < 10; i++ {
		if s.ctx.Err() != nil {
			return
		}
		logs.Notice("try to connect to the server", i+1)
		m, err := s.dial()
		if err != nil {
			logs.Error(err)
			continue
		}
		if s.tryPublish(m) {
			logs.Info("p2p link to the server is up")
		}
		return
	}
}

// tryPublish makes m the current mux, unless Close has already run since
// the dial that built it started: that dial has no deadline, so Close and a
// straggler still finishing one can genuinely race, and closed is checked
// and set in the same critical section Close uses -- checking s.ctx.Err()
// here instead would race Close's own cancel()-then-read-mux sequence, late
// enough that this could still publish into a session Close will never look
// at again, orphaning the mux it just built.
func (s *p2pSession) tryPublish(m *nps_mux.Mux) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		m.Close()
		return false
	}
	old := s.mux
	s.mux = m
	s.mu.Unlock()
	if old != nil {
		// Can happen if something else (today, nothing does) races a
		// rebuild for the same session; closing it here rather than just
		// overwriting it avoids leaking its mux goroutines and socket.
		old.Close()
	}
	return true
}

// dial does the WORK_P2P handshake and UDP hole-punch. It touches no shared
// state, so it can run however long that takes with no lock held.
func (s *p2pSession) dial() (*nps_mux.Mux, error) {
	tmpConn, err := common.GetLocalUdpAddr()
	if err != nil {
		return nil, err
	}
	localAddr := tmpConn.LocalAddr().String()

	remoteConn, err := NewConn(s.cfg.Tp, s.cfg.VKey, s.cfg.Server, common.WORK_P2P, s.cfg.ProxyUrl)
	if err != nil {
		return nil, err
	}
	// Only needed to fetch the provider's rendezvous address below; nothing
	// after this point uses it, so every return from here on must close it.
	defer remoteConn.Close()
	if _, err := remoteConn.Write([]byte(crypt.Md5(s.l.Password))); err != nil {
		return nil, err
	}
	rAddr, err := remoteConn.GetShortLenContent()
	if err != nil {
		return nil, err
	}
	remoteAddress, localConn, err := handleP2PUdp(localAddr, string(rAddr), crypt.Md5(s.l.Password), common.WORK_P2P_VISITOR)
	if err != nil {
		return nil, err
	}
	udpTunnel, err := kcp.NewConn(remoteAddress, nil, 150, 3, localConn)
	if err != nil || udpTunnel == nil {
		localConn.Close()
		if err == nil {
			err = errors.New("kcp: could not create a session")
		}
		return nil, err
	}
	logs.Trace("successful create a connection with server", remoteAddress)
	conn.SetUdpSession(udpTunnel)
	secured, err := p2pSecureDial(udpTunnel, crypt.Md5(s.l.Password))
	if err != nil {
		udpTunnel.Close()
		return nil, err
	}
	return nps_mux.NewMux(secured, "kcp", s.cfg.DisconnectTime), nil
}

// p2pSecureDial is the visitor side of securing a freshly hole-punched KCP
// session: a TLS handshake, then a proof that this end holds the tunnel's
// password, and a check of the provider's answering proof, so the stream
// that follows cannot be read or forged by whoever else is on the NAT-punched
// path. It is the same HMAC-over-the-TLS-exporter scheme the bridge
// connection uses for vkey (see lib/bridgetls), keyed by this tunnel's
// password instead: a p2p session has no vkey of its own, but the password
// is likewise known to both ends and never has to cross the wire for this.
func p2pSecureDial(raw net.Conn, key string) (net.Conn, error) {
	secured, err := bridgetls.Client(raw, bridgetls.ClientConfig())
	if err != nil {
		return nil, err
	}
	exporter, err := bridgetls.Exporter(secured)
	if err != nil {
		secured.Close()
		return nil, err
	}
	hello := bridgetls.Hello(version.Protocol, version.VERSION, common.WORK_P2P_VISITOR)
	proof := bridgetls.ClientProof(key, exporter, hello)
	secured.SetDeadline(time.Now().Add(10 * time.Second))
	defer secured.SetDeadline(time.Time{})
	if _, err := secured.Write(append(hello, proof...)); err != nil {
		secured.Close()
		return nil, err
	}
	c := conn.NewConn(secured)
	flag, err := c.ReadFlag()
	if err != nil {
		secured.Close()
		return nil, err
	}
	if flag != common.VERIFY_SUCCESS {
		secured.Close()
		return nil, errors.New("p2p: the peer did not accept this tunnel's password")
	}
	got, err := c.GetShortContent(bridgetls.ProofLen)
	if err != nil {
		secured.Close()
		return nil, err
	}
	if !bridgetls.Equal(got, bridgetls.ServerProof(key, exporter, proof)) {
		secured.Close()
		return nil, errors.New("p2p: ALERT the peer did not prove it holds this tunnel's password: may be a man in the middle")
	}
	return secured, nil
}

// SendLinkInfo implements server/proxy.NetBridge: open a stream on the
// current mux, or report there is none to open one on. A failure here is
// not treated as "the mux is dead": NewConn can fail with the mux still
// healthy (the peer refusing one stream, or a 2-minute wait for its ack
// timing out, neither of which nps-mux itself treats as closing the mux),
// and monitor's own IsClosed check already catches a mux that really is
// dead without this needing to guess.
func (s *p2pSession) SendLinkInfo(clientId int, link *conn.Link, t *file.Tunnel) (net.Conn, error) {
	s.mu.RLock()
	m := s.mux
	s.mu.RUnlock()
	if m == nil {
		return nil, errNoP2PSession
	}
	nowConn, err := m.NewConn()
	if err != nil {
		return nil, err
	}
	if _, err := conn.NewConn(nowConn).SendInfo(link, ""); err != nil {
		return nil, err
	}
	return nowConn, nil
}
