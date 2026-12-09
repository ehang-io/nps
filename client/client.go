package client

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"ehang.io/nps-mux"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/astaxie/beego/logs"
	"github.com/xtaci/kcp-go"

	"ehang.io/nps/lib/bridgetls"
	"ehang.io/nps/lib/common"
	"ehang.io/nps/lib/config"
	"ehang.io/nps/lib/conn"
	"ehang.io/nps/lib/crypt"
	"ehang.io/nps/lib/selfupdate"
	"ehang.io/nps/lib/sysstat"
)

type TRPClient struct {
	svrAddr        string
	bridgeConnType string
	proxyUrl       string
	vKey           string
	p2pAddr        map[string]string
	tunnel         *nps_mux.Mux
	signal         *conn.Conn
	ticker         *time.Ticker
	cnf            *config.Config
	disconnectTime int
	once           sync.Once
	closed         chan struct{}
}

//new client
func NewRPClient(svraddr string, vKey string, bridgeConnType string, proxyUrl string, cnf *config.Config, disconnectTime int) *TRPClient {
	return &TRPClient{
		svrAddr:        svraddr,
		p2pAddr:        make(map[string]string, 0),
		vKey:           vKey,
		bridgeConnType: bridgeConnType,
		proxyUrl:       proxyUrl,
		cnf:            cnf,
		disconnectTime: disconnectTime,
		once:           sync.Once{},
		closed:         make(chan struct{}),
	}
}

var NowStatus int
var CloseClient bool

//start
func (s *TRPClient) Start() {
	CloseClient = false
retry:
	if CloseClient {
		return
	}
	NowStatus = 0
	c, err := NewConn(s.bridgeConnType, s.vKey, s.svrAddr, common.WORK_MAIN, s.proxyUrl)
	if err != nil {
		logs.Error("The connection server failed and will be reconnected in five seconds, error", err.Error())
		time.Sleep(time.Second * 5)
		goto retry
	}
	if c == nil {
		logs.Error("Error data from server, and will be reconnected in five seconds")
		time.Sleep(time.Second * 5)
		goto retry
	}
	logs.Info("Successful connection with server %s", s.svrAddr)
	// Reaching this point is what makes a freshly installed binary
	// trustworthy: it started, it speaks the protocol, and the server
	// accepted it. If an update is being verified, this clears it.
	selfupdate.Confirm()
	//monitor the connection
	go s.ping()
	s.signal = c
	//start a channel connection
	go s.newChan()
	//start health check if the it's open
	if s.cnf != nil && len(s.cnf.Healths) > 0 {
		go heathCheck(s.cnf.Healths, s.signal)
	}
	NowStatus = 1
	//msg connection, eg udp
	s.handleMain()
}

//handle main connection
func (s *TRPClient) handleMain() {
readLoop:
	for {
		flags, err := s.signal.ReadFlag()
		if err != nil {
			logs.Error("Accept server data error %s, end this service", err.Error())
			break
		}
		switch flags {
		case common.NEW_UDP_CONN:
			//read server udp addr and password
			if lAddr, err := s.signal.GetShortLenContent(); err != nil {
				logs.Warn(err)
				return
			} else if pwd, err := s.signal.GetShortLenContent(); err == nil {
				var localAddr string
				//The local port remains unchanged for a certain period of time
				if v, ok := s.p2pAddr[crypt.Md5(string(pwd)+strconv.Itoa(int(time.Now().Unix()/100)))]; !ok {
					tmpConn, err := common.GetLocalUdpAddr()
					if err != nil {
						logs.Error(err)
						return
					}
					localAddr = tmpConn.LocalAddr().String()
				} else {
					localAddr = v
				}
				go s.newUdpConn(localAddr, string(lAddr), string(pwd))
			}
		case common.WORK_UPDATE:
			// The tag always follows the flag, empty meaning "the latest
			// release".
			tag, err := s.signal.GetShortLenContent()
			if err != nil {
				// Leave through the loop, not out of the function: the exit
				// below closes the mux tunnel and resets NowStatus, and
				// returning here would leak both and leave this client
				// reported as connected while it reconnects.
				logs.Warn("update: cannot read the requested tag,", err)
				break readLoop
			}
			logs.Info("update: the server asked this client to update to %q", string(tag))
			go func(tag string) {
				if err := selfupdate.Apply(tag); err != nil {
					logs.Error("update:", err)
				}
			}(string(tag))
		}
	}
	s.Close()
}

func (s *TRPClient) newUdpConn(localAddr, rAddr string, md5Password string) {
	var localConn net.PacketConn
	var err error
	var remoteAddress string
	if remoteAddress, localConn, err = handleP2PUdp(localAddr, rAddr, md5Password, common.WORK_P2P_PROVIDER); err != nil {
		logs.Error(err)
		return
	}
	l, err := kcp.ServeConn(nil, 150, 3, localConn)
	if err != nil {
		logs.Error(err)
		return
	}
	logs.Trace("start local p2p udp listen, local address", localConn.LocalAddr().String())
	// A certificate exists only to carry a key for the TLS handshake that
	// follows; nothing checks it, so one per listen is enough, not one per
	// connection accepted below.
	tlsConfig, err := bridgetls.ServerConfig()
	if err != nil {
		logs.Error(err)
		l.Close()
		return
	}
	for {
		udpTunnel, err := l.AcceptKCP()
		if err != nil {
			logs.Error(err)
			l.Close()
			return
		}
		if udpTunnel.RemoteAddr().String() != string(remoteAddress) {
			continue
		}
		conn.SetUdpSession(udpTunnel)
		logs.Trace("successful connection with client ,address %s", udpTunnel.RemoteAddr().String())
		secured, err := p2pSecureAccept(udpTunnel, tlsConfig, md5Password)
		if err != nil {
			// Rejecting this one connection, not the listen: a genuine visitor
			// may still be about to punch through behind it.
			logs.Error(err)
			udpTunnel.Close()
			continue
		}
		//read link info from remote
		conn.Accept(nps_mux.NewMux(secured, s.bridgeConnType, s.disconnectTime), func(c net.Conn) {
			go s.handleChan(c)
		})
		break
	}
}

// p2pSecureAccept is the provider side of p2pSecureDial: a TLS handshake,
// then a check that whoever is on the other end can prove they hold this
// tunnel's password, the one secret both ends have without it ever crossing
// the wire for this.
func p2pSecureAccept(raw net.Conn, tlsConfig *tls.Config, key string) (net.Conn, error) {
	secured, err := bridgetls.Server(raw, tlsConfig)
	if err != nil {
		return nil, err
	}
	c := conn.NewConn(secured)
	// A deadline on both directions, not just reads: the two writes below
	// (the rejection and the success reply) go straight to the KCP session
	// with nothing else bounding them, and this call runs inline in
	// newUdpConn's accept loop, not its own goroutine -- a peer that
	// completes the handshake and then stops reading would otherwise block
	// that loop forever instead of for at most this long.
	secured.SetDeadline(time.Now().Add(10 * time.Second))
	defer secured.SetDeadline(time.Time{})
	protocol, err := c.GetShortLenContent()
	if err != nil {
		secured.Close()
		return nil, err
	}
	vs, err := c.GetShortLenContent()
	if err != nil {
		secured.Close()
		return nil, err
	}
	flag, err := c.ReadFlag()
	if err != nil {
		secured.Close()
		return nil, err
	}
	proof, err := c.GetShortContent(bridgetls.ProofLen)
	if err != nil {
		secured.Close()
		return nil, err
	}
	exporter, err := bridgetls.Exporter(secured)
	if err != nil {
		secured.Close()
		return nil, err
	}
	hello := bridgetls.Hello(string(protocol), string(vs), flag)
	if !bridgetls.Equal(bridgetls.ClientProof(key, exporter, hello), proof) {
		c.Write([]byte(common.VERIFY_EER))
		secured.Close()
		return nil, errors.New("p2p: a connection proved it did not hold this tunnel's password")
	}
	if _, err := c.Write(append([]byte(common.VERIFY_SUCCESS), bridgetls.ServerProof(key, exporter, proof)...)); err != nil {
		secured.Close()
		return nil, err
	}
	return secured, nil
}

//pmux tunnel
func (s *TRPClient) newChan() {
	tunnel, err := NewConn(s.bridgeConnType, s.vKey, s.svrAddr, common.WORK_CHAN, s.proxyUrl)
	if err != nil {
		logs.Error("connect to ", s.svrAddr, "error:", err)
		return
	}
	s.tunnel = nps_mux.NewMuxStats(tunnel.Conn, s.bridgeConnType, s.disconnectTime, sysstat.Latest, nil)
	for {
		src, err := s.tunnel.Accept()
		if err != nil {
			logs.Warn(err)
			s.Close()
			break
		}
		go s.handleChan(src)
	}
}

func (s *TRPClient) handleChan(src net.Conn) {
	lk, err := conn.NewConn(src).GetLinkInfo()
	if err != nil || lk == nil {
		src.Close()
		logs.Error("get connection info from server error ", err)
		return
	}
	//host for target processing
	lk.Host = common.FormatAddress(lk.Host)
	//if Conn type is http, read the request and log
	if lk.ConnType == "http" {
		if targetConn, err := net.DialTimeout(common.CONN_TCP, lk.Host, lk.Option.Timeout); err != nil {
			logs.Warn("connect to %s error %s", lk.Host, err.Error())
			src.Close()
		} else {
			srcConn := conn.GetConn(src, lk.Crypt, lk.Compress, nil, false)
			go func() {
				common.CopyBuffer(srcConn, targetConn)
				srcConn.Close()
				targetConn.Close()
			}()
			for {
				if r, err := http.ReadRequest(bufio.NewReader(srcConn)); err != nil {
					srcConn.Close()
					targetConn.Close()
					break
				} else {
					logs.Trace("http request, method %s, host %s, url %s, remote address %s", r.Method, r.Host, r.URL.Path, r.RemoteAddr)
					r.Write(targetConn)
				}
			}
		}
		return
	}
	if lk.ConnType == "udp5" {
		logs.Trace("new %s connection with the goal of %s, remote address:%s", lk.ConnType, lk.Host, lk.RemoteAddr)
		s.handleUdp(src)
	}
	//connect to target if conn type is tcp or udp
	if targetConn, err := net.DialTimeout(lk.ConnType, lk.Host, lk.Option.Timeout); err != nil {
		logs.Warn("connect to %s error %s", lk.Host, err.Error())
		src.Close()
	} else {
		logs.Trace("new %s connection with the goal of %s, remote address:%s", lk.ConnType, lk.Host, lk.RemoteAddr)
		conn.CopyWaitGroup(src, targetConn, lk.Crypt, lk.Compress, nil, nil, false, nil)
	}
}

func (s *TRPClient) handleUdp(serverConn net.Conn) {
	// bind a local udp port
	local, err := net.ListenUDP("udp", nil)
	defer serverConn.Close()
	if err != nil {
		logs.Error("bind local udp port error ", err.Error())
		return
	}
	defer local.Close()
	go func() {
		defer serverConn.Close()
		b := common.BufPoolUdp.Get().([]byte)
		defer common.BufPoolUdp.Put(b)
		for {
			n, raddr, err := local.ReadFrom(b)
			if err != nil {
				logs.Error("read data from remote server error", err.Error())
			}
			buf := bytes.Buffer{}
			dgram := common.NewUDPDatagram(common.NewUDPHeader(0, 0, common.ToSocksAddr(raddr)), b[:n])
			dgram.Write(&buf)
			b, err := conn.GetLenBytes(buf.Bytes())
			if err != nil {
				logs.Warn("get len bytes error", err.Error())
				continue
			}
			if _, err := serverConn.Write(b); err != nil {
				logs.Error("write data to remote  error", err.Error())
				return
			}
		}
	}()
	b := common.BufPoolUdp.Get().([]byte)
	defer common.BufPoolUdp.Put(b)
	for {
		n, err := serverConn.Read(b)
		if err != nil {
			logs.Error("read udp data from server error ", err.Error())
			return
		}

		udpData, err := common.ReadUDPDatagram(bytes.NewReader(b[:n]))
		if err != nil {
			logs.Error("unpack data error", err.Error())
			return
		}
		raddr, err := net.ResolveUDPAddr("udp", udpData.Header.Addr.String())
		if err != nil {
			logs.Error("build remote addr err", err.Error())
			continue // drop silently
		}
		_, err = local.WriteTo(udpData.Data, raddr)
		if err != nil {
			logs.Error("write data to remote ", raddr.String(), "error", err.Error())
			return
		}
	}
}

// Whether the monitor channel is closed
func (s *TRPClient) ping() {
	s.ticker = time.NewTicker(time.Second * 5)
	for {
		select {
		case <-s.ticker.C:
			if s.tunnel != nil && s.tunnel.IsClosed() {
				s.Close()
				return
			}
		case <-s.closed:
			// Closed from elsewhere. closing stops the ticker, so without
			// this case the loop would wait on it forever, one goroutine
			// per lost session.
			return
		}
	}
}

func (s *TRPClient) Close() {
	s.once.Do(s.closing)
}

func (s *TRPClient) closing() {
	CloseClient = true
	NowStatus = 0
	close(s.closed)
	if s.tunnel != nil {
		_ = s.tunnel.Close()
	}
	if s.signal != nil {
		_ = s.signal.Close()
	}
	if s.ticker != nil {
		s.ticker.Stop()
	}
}
