package client

import (
	"context"
	"net"
	"net/http"
	"sync"

	"ehang.io/nps-mux"
	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/config"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/crypt"
	"ehang.io/nps/lib/file"
	"ehang.io/nps/server/proxy"
	"github.com/astaxie/beego/logs"
)

// lock guards only this connection cycle's bookkeeping -- which listeners,
// file servers and p2p sessions belong to it, and the context that tells
// them when it ends -- not any module's own state. Each p2pSession has its
// own mutex for that (p2p_session.go); secretLinks already did too
// (secretlinks.go).
var (
	LocalServer []*net.TCPListener
	fileServer  []*http.Server
	p2pSessions []*p2pSession
	lock        sync.Mutex

	cycleCtx    context.Context
	cycleCancel context.CancelFunc
)

func CloseLocalServer() {
	closeSecretLinks()
	lock.Lock()
	if cycleCancel != nil {
		cycleCancel()
		cycleCtx, cycleCancel = nil, nil
	}
	closingSessions := p2pSessions
	p2pSessions = nil
	// Snapshotted and cleared here, closed after unlock below: a listener or
	// file server StartLocalServer/startLocalFileServer is mid-appending
	// right now is neither lost from the slice nor raced over its header.
	closingListeners := LocalServer
	LocalServer = nil
	closingFileServers := fileServer
	fileServer = nil
	lock.Unlock()
	// cycleCancel already stopped each session's monitor goroutine, but does
	// not by itself close its mux/conn.
	for _, s := range closingSessions {
		s.Close()
	}
	for _, v := range closingListeners {
		v.Close()
	}
	for _, v := range closingFileServers {
		v.Close()
	}
}

func startLocalFileServer(config *config.CommonConfig, t *file.Tunnel, vkey string) {
	remoteConn, err := NewConn(config.Tp, vkey, config.Server, common.WORK_FILE, config.ProxyUrl)
	if err != nil {
		logs.Error("Local connection server failed ", err.Error())
		return
	}
	srv := &http.Server{
		Handler: http.StripPrefix(t.StripPre, http.FileServer(http.Dir(t.LocalPath))),
	}
	logs.Info("start local file system, local path %s, strip prefix %s ,remote port %s ", t.LocalPath, t.StripPre, t.Ports)
	lock.Lock()
	fileServer = append(fileServer, srv)
	lock.Unlock()
	listener := nps_mux.NewMux(remoteConn.Conn, common.CONN_TCP, config.DisconnectTime)
	logs.Error(srv.Serve(listener))
}

// registerP2PSession starts a p2p session for l on the current connection
// cycle and tracks it so CloseLocalServer can stop it on reconnect. Getting
// the cycle's context and registering the session it is handed to must be
// one critical section, not two: CloseLocalServer between them would cancel
// the context fetched here before this session is tracked to be cancelled
// again, leaving it built from an already-done context that never dials.
func registerP2PSession(cfg *config.CommonConfig, l *config.LocalServer) *p2pSession {
	lock.Lock()
	defer lock.Unlock()
	if cycleCtx == nil {
		cycleCtx, cycleCancel = context.WithCancel(context.Background())
	}
	s := startP2PSession(cycleCtx, cfg, l)
	p2pSessions = append(p2pSessions, s)
	return s
}

func StartLocalServer(l *config.LocalServer, config *config.CommonConfig) error {
	task := &file.Tunnel{
		Port:     l.Port,
		ServerIp: "0.0.0.0",
		Status:   true,
		Client: &file.Client{
			Cnf: &file.Config{
				U:        "",
				P:        "",
				Compress: config.Client.Cnf.Compress,
			},
			Status:    true,
			RateLimit: 0,
			Flow:      &file.Flow{},
		},
		Flow:   &file.Flow{},
		Target: &file.Target{},
	}
	switch l.Type {
	case "p2ps":
		s := registerP2PSession(config, l)
		logs.Info("successful start-up of local socks5 monitoring, port", l.Port)
		return proxy.NewSock5ModeServer(s, task).Start()
	case "p2pt":
		s := registerP2PSession(config, l)
		logs.Info("successful start-up of local tcp trans monitoring, port", l.Port)
		return proxy.NewTunnelModeServer(proxy.HandleTrans, s, task).Start()
	case "p2p", "secret":
		listener, err := net.ListenTCP("tcp", &net.TCPAddr{net.ParseIP("0.0.0.0"), l.Port, ""})
		if err != nil {
			logs.Error("local listener startup failed port %d, error %s", l.Port, err.Error())
			return err
		}
		lock.Lock()
		LocalServer = append(LocalServer, listener)
		lock.Unlock()
		var session *p2pSession
		if l.Type == "secret" {
			startSecretLinks(config, l) // up before the first connection comes
		} else {
			session = registerP2PSession(config, l)
		}
		logs.Info("successful start-up of local tcp monitoring, port", l.Port)
		conn.Accept(listener, func(c net.Conn) {
			logs.Trace("new %s connection", l.Type)
			if l.Type == "secret" {
				handleSecret(c, config, l)
			} else if l.Type == "p2p" {
				handleP2PVisitor(c, config, l, session)
			}
		})
	}
	return nil
}

func handleSecret(localTcpConn net.Conn, config *config.CommonConfig, l *config.LocalServer) {
	// On a link if one is up, which saves everything a new connection costs;
	// otherwise, or if the link turns out to be broken, a connection of its own.
	if links := linksOf(l); links != nil {
		if st, ok := links.open(); ok {
			if _, err := st.Write([]byte(crypt.Md5(l.Password))); err == nil {
				conn.CopyWaitGroup(st, localTcpConn, false, false, nil, nil, false, nil)
				return
			}
			st.Close()
		}
	}
	remoteConn, err := NewConn(config.Tp, config.VKey, config.Server, common.WORK_SECRET, config.ProxyUrl)
	if err != nil {
		logs.Error("Local connection server failed ", err.Error())
		localTcpConn.Close()
		return
	}
	if _, err := remoteConn.Write([]byte(crypt.Md5(l.Password))); err != nil {
		logs.Error("Local connection server failed ", err.Error())
		localTcpConn.Close()
		return
	}
	conn.CopyWaitGroup(remoteConn.Conn, localTcpConn, false, false, nil, nil, false, nil)
}

func handleP2PVisitor(localTcpConn net.Conn, config *config.CommonConfig, l *config.LocalServer, session *p2pSession) {
	if session == nil || session.Dead() {
		logs.Notice("new conn, P2P can not penetrate successfully, traffic will be transferred through the server")
		handleSecret(localTcpConn, config, l)
		return
	}
	logs.Trace("start trying to connect with the server")
	//TODO just support compress now because there is not tls file in client packages
	link := conn.NewLink(common.CONN_TCP, l.Target, false, config.Client.Cnf.Compress, localTcpConn.LocalAddr().String(), false)
	if target, err := session.SendLinkInfo(0, link, nil); err != nil {
		logs.Error(err)
		localTcpConn.Close()
		return
	} else {
		conn.CopyWaitGroup(target, localTcpConn, false, config.Client.Cnf.Compress, nil, nil, false, nil)
	}
}
