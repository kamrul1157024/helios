package lantls

import (
	"bufio"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// sniffTimeout bounds how long a connection may sit silent before its first
// byte decides what it is.
const sniffTimeout = 10 * time.Second

// tlsHandshakeRecord is the first byte of every TLS ClientHello.
const tlsHandshakeRecord = 0x16

// HTTPSRequiredMessage is what a plain-HTTP client on the LAN is told.
const HTTPSRequiredMessage = "This Helios daemon now uses HTTPS on your local network. Update the app and scan a new pairing QR."

// NewListener serves TLS to any connection that opens with a ClientHello and
// plain HTTP to loopback peers, which is how the desktop app on the same
// machine and every other tunnel provider reach the public port. A plain
// connection from anywhere else is told to pair again and closed (spec 68,
// 1.3).
func NewListener(inner net.Listener, cfg *tls.Config) net.Listener {
	l := &sniffListener{
		inner: inner,
		cfg:   cfg,
		conns: make(chan net.Conn),
		errs:  make(chan error),
		done:  make(chan struct{}),
	}
	go l.acceptLoop()
	return l
}

type sniffListener struct {
	inner net.Listener
	cfg   *tls.Config
	conns chan net.Conn
	errs  chan error
	done  chan struct{}
	once  sync.Once
}

func (l *sniffListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case err := <-l.errs:
		return nil, err
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *sniffListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.inner.Close()
}

func (l *sniffListener) Addr() net.Addr { return l.inner.Addr() }

// acceptLoop hands each raw connection to its own classifier, so one silent
// client cannot hold up the next.
func (l *sniffListener) acceptLoop() {
	for {
		c, err := l.inner.Accept()
		if err != nil {
			select {
			case l.errs <- err:
			case <-l.done:
				return
			}
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go l.classify(c)
	}
}

func (l *sniffListener) classify(c net.Conn) {
	out, ok := l.sniff(c)
	if !ok {
		return
	}
	select {
	case l.conns <- out:
	case <-l.done:
		out.Close()
	}
}

// sniff reads the first byte and returns the connection to serve, or false
// when it has dealt with the connection itself.
func (l *sniffListener) sniff(c net.Conn) (net.Conn, bool) {
	if err := c.SetReadDeadline(time.Now().Add(sniffTimeout)); err != nil {
		c.Close()
		return nil, false
	}
	var first [1]byte
	if _, err := io.ReadFull(c, first[:]); err != nil {
		c.Close()
		return nil, false
	}
	if err := c.SetReadDeadline(time.Time{}); err != nil {
		c.Close()
		return nil, false
	}
	pc := &prefixConn{Conn: c, prefix: first[:]}

	switch {
	case first[0] == tlsHandshakeRecord:
		return tls.Server(pc, l.cfg), true
	case isLoopback(c.RemoteAddr()):
		return pc, true
	default:
		refusePlain(pc)
		return nil, false
	}
}

// refusePlain reads the request, so the client sees the answer rather than a
// reset, then says why and closes. Nothing the client sent is acted on.
func refusePlain(c net.Conn) {
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(sniffTimeout)); err != nil {
		return
	}
	req, err := http.ReadRequest(bufio.NewReader(io.LimitReader(c, 16<<10)))
	if err != nil {
		return
	}
	req.Body.Close()
	body := fmt.Sprintf(`{"error":"https_required","message":%q}`, HTTPSRequiredMessage)
	resp := fmt.Sprintf("HTTP/1.1 426 Upgrade Required\r\nUpgrade: TLS/1.3\r\nConnection: close\r\n"+
		"Content-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	if _, err := io.WriteString(c, resp); err != nil {
		return
	}
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// prefixConn gives back the byte the sniffer read before the rest.
type prefixConn struct {
	net.Conn
	prefix []byte
}

func (c *prefixConn) Read(p []byte) (int, error) {
	if len(c.prefix) > 0 {
		n := copy(p, c.prefix)
		c.prefix = c.prefix[n:]
		return n, nil
	}
	return c.Conn.Read(p)
}
