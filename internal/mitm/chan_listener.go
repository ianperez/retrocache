package mitm

import (
	"bufio"
	"context"
	"net"
	"sync"
)

type dummyAddr string

func (a dummyAddr) Network() string { return "tcp" }
func (a dummyAddr) String() string  { return string(a) }

// chanListener is an unbuffered net.Listener that hands off raw *tls.Conn connections from
// hijacked HTTP CONNECT requests into a single shared internal *http.Server.
type chanListener struct {
	ch        chan net.Conn
	done      chan struct{}
	closeOnce sync.Once
	addr      net.Addr
}

func newChanListener(addr net.Addr) *chanListener {
	if addr == nil {
		addr = dummyAddr("retrocache-mitm-internal")
	}
	return &chanListener{
		ch:   make(chan net.Conn),
		done: make(chan struct{}),
		addr: addr,
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case <-l.done:
		return nil, net.ErrClosed
	default:
	}
	select {
	case <-l.done:
		return nil, net.ErrClosed
	case c := <-l.ch:
		return c, nil
	}
}

func (l *chanListener) Enqueue(ctx context.Context, c net.Conn) error {
	select {
	case <-l.done:
		return net.ErrClosed
	default:
	}
	select {
	case <-l.done:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	case l.ch <- c:
		return nil
	}
}

func (l *chanListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return l.addr }

// bufferedConn wraps a hijacked net.Conn, draining any pipelined bytes buffered in bufio.Reader,
// forwarding CloseWrite(), and carrying expectedHost inside tls.Server so the outer *tls.Conn
// remains unwrapped for Go's net/http native c.rwc.(*tls.Conn) handshake & r.TLS population.
type bufferedConn struct {
	net.Conn
	r            *bufio.Reader
	expectedHost string
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	if b.r != nil && b.r.Buffered() > 0 {
		return b.r.Read(p)
	}
	return b.Conn.Read(p)
}

func (b *bufferedConn) CloseWrite() error {
	if cw, ok := b.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}
