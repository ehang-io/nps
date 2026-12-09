package client

import (
	"io"
	"net"
	"testing"

	"ehang.io/nps/lib/bridgetls"
)

// p2pSecurePair runs p2pSecureDial and p2pSecureAccept against each other
// over loopback TCP, standing in for the hole-punched KCP session: both
// functions just need a net.Conn, and TLS over TCP exercises the same
// handshake and proof exchange. It returns both sides' outcomes rather than
// failing on a mismatch itself, so a test can check either side's error
// without the other short-circuiting it.
func p2pSecurePair(t *testing.T, dialKey, acceptKey string) (dialConn net.Conn, dialErr error, acceptConn net.Conn, acceptErr error) {
	tlsConfig, err := bridgetls.ServerConfig()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	type result struct {
		c   net.Conn
		err error
	}
	acceptCh := make(chan result, 1)
	go func() {
		raw, err := l.Accept()
		if err != nil {
			acceptCh <- result{nil, err}
			return
		}
		c, err := p2pSecureAccept(raw, tlsConfig, acceptKey)
		acceptCh <- result{c, err}
	}()

	raw, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	dialConn, dialErr = p2pSecureDial(raw, dialKey)
	res := <-acceptCh
	acceptConn, acceptErr = res.c, res.err
	return
}

func TestP2PSecureHandshakeSucceedsWithMatchingPassword(t *testing.T) {
	dialConn, dialErr, acceptConn, acceptErr := p2pSecurePair(t, "tunnel-password", "tunnel-password")
	if dialErr != nil {
		t.Fatalf("dial side: %v", dialErr)
	}
	if acceptErr != nil {
		t.Fatalf("accept side: %v", acceptErr)
	}
	defer dialConn.Close()
	defer acceptConn.Close()

	// The two ends must actually be the same secured session, not two
	// independently-succeeding handshakes: write one way, read the other.
	done := make(chan struct{})
	go func() {
		defer close(done)
		acceptConn.Write([]byte("ping"))
	}()
	buf := make([]byte, 4)
	if _, err := io.ReadFull(dialConn, buf); err != nil {
		t.Fatalf("read across the secured session: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("got %q, want %q", buf, "ping")
	}
	<-done
}

func TestP2PSecureRejectsAMismatchedPassword(t *testing.T) {
	dialConn, dialErr, acceptConn, acceptErr := p2pSecurePair(t, "visitor-knows-this", "provider-knows-that")
	if dialErr == nil {
		dialConn.Close()
		t.Fatal("the dial side accepted a provider that did not prove the same password")
	}
	if acceptErr == nil {
		acceptConn.Close()
		t.Fatal("the accept side accepted a visitor that did not prove the same password")
	}
}
