package mitm

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ianperez/retrocache/internal/upstream"
)

const (
	connectWriteResponseTimeout = 5 * time.Second
	connectEnqueueTimeout       = 5 * time.Second
	passthroughDialTimeout      = 15 * time.Second
	passthroughIdleTimeout      = 5 * time.Minute
)

var errSSRFBlocked = errors.New("passthrough target IP blocked by SSRF policy")

var blockedSSRFPrefixes = []netip.Prefix{
	// IPv4 special-use / non-public ranges
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	// IPv6 special-use / translation / documentation / deprecated ranges
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

func checkSSRFAddr(addr netip.Addr) error {
	// Reject zoned IPv6 addresses BEFORE Unmap()/Prefix.Contains because netip.Prefix.Contains
	// unconditionally returns false for any zoned IP (e.g. fe80::1%eth0).
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IP %q", errSSRFBlocked, addr)
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() {
		return fmt.Errorf("%w: non-public IP %s", errSSRFBlocked, addr)
	}
	for _, pfx := range blockedSSRFPrefixes {
		if pfx.Contains(addr) {
			return fmt.Errorf("%w: special-use IP %s in %s", errSSRFBlocked, addr, pfx)
		}
	}
	return nil
}

func ssrfDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w: unparseable target %q", errSSRFBlocked, address)
	}
	return checkSSRFAddr(ap.Addr())
}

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

// connectProxy implements Mode 1: explicit HTTP CONNECT proxy with allowlist-only TLS MITM
// and optional SSRF-hardened raw port-443 passthrough.
type connectProxy struct {
	listenAddr       string
	ca               *CA
	dispatcher       http.Handler
	allowPassthrough bool
	logger           *slog.Logger

	// dialContextFn is used for raw passthrough tunnels; defaults to SSRF-hardened net.Dialer,
	// overridable in package tests.
	dialContextFn func(ctx context.Context, network, addr string) (net.Conn, error)

	outerLn        net.Listener
	connectHTTPSrv *http.Server
	chanLn         *chanListener
	mitmHTTPSrv    *http.Server

	passthroughCtx    context.Context
	passthroughCancel context.CancelFunc

	mu                sync.Mutex
	closed            bool
	activePassthrough map[net.Conn]struct{}
	handoffWG         sync.WaitGroup
	passthroughWG     sync.WaitGroup
}

func newConnectProxy(
	listenAddr string,
	ca *CA,
	dispatcher http.Handler,
	allowPassthrough bool,
	upstreamDNS string,
	logger *slog.Logger,
) *connectProxy {
	if logger == nil {
		logger = slog.Default()
	}
	ptCtx, ptCancel := context.WithCancel(context.Background())

	dialer := &net.Dialer{
		Timeout:   passthroughDialTimeout,
		KeepAlive: 30 * time.Second,
		Control:   ssrfDialControl,
		Resolver:  upstream.NewCustomResolver(upstreamDNS),
	}

	p := &connectProxy{
		listenAddr:        listenAddr,
		ca:                ca,
		dispatcher:        dispatcher,
		allowPassthrough:  allowPassthrough,
		logger:            logger,
		dialContextFn:     dialer.DialContext,
		passthroughCtx:    ptCtx,
		passthroughCancel: ptCancel,
		activePassthrough: make(map[net.Conn]struct{}),
	}

	p.connectHTTPSrv = &http.Server{
		Addr:              listenAddr,
		Handler:           p,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// Explicitly disable HTTP/2 on the plaintext CONNECT proxy server.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
	}

	p.mitmHTTPSrv = &http.Server{
		Handler:           dispatcher,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Explicitly match TLSConfigForHost's HTTP/1.1-only ALPN.
		TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		ErrorLog:     slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if tc, ok := c.(*tls.Conn); ok {
				if bc, ok := tc.NetConn().(*bufferedConn); ok && bc.expectedHost != "" {
					return withExpectedHost(ctx, bc.expectedHost)
				}
			}
			return ctx
		},
	}

	return p
}

// Start synchronously binds the CONNECT TCP listener and spawns both the internal MITM HTTP server
// and the outer CONNECT HTTP server.
func (p *connectProxy) Start(errCh chan<- error) error {
	ln, err := net.Listen("tcp", p.listenAddr)
	if err != nil {
		return fmt.Errorf("bind MITM CONNECT listener on %q: %w", p.listenAddr, err)
	}
	p.outerLn = ln
	p.chanLn = newChanListener(ln.Addr())

	// Start internal MITM HTTP server first so it is ready to accept enqueued *tls.Conn immediately.
	go func() {
		defer p.chanLn.Close()
		if err := p.mitmHTTPSrv.Serve(p.chanLn); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			select {
			case errCh <- fmt.Errorf("mitm internal HTTP server failed: %w", err):
			default:
			}
		}
	}()

	go func() {
		if err := p.connectHTTPSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			select {
			case errCh <- fmt.Errorf("mitm CONNECT proxy failed: %w", err):
			default:
			}
		}
	}()

	return nil
}

// Addr returns the bound listener address, or the configured address if not started.
func (p *connectProxy) Addr() string {
	if p.outerLn != nil {
		return p.outerLn.Addr().String()
	}
	return p.listenAddr
}

// BeginShutdown marks the proxy closed under mutex, cancels passthrough dials, and closes active passthrough sockets.
func (p *connectProxy) BeginShutdown() {
	p.mu.Lock()
	p.closed = true
	p.passthroughCancel()
	conns := make([]net.Conn, 0, len(p.activePassthrough))
	for c := range p.activePassthrough {
		conns = append(conns, c)
	}
	p.mu.Unlock()

	for _, c := range conns {
		_ = c.Close()
	}
}

// ShutdownOuter drains the outer plaintext CONNECT server (forcing Close on timeout).
func (p *connectProxy) ShutdownOuter(ctx context.Context) error {
	if p.connectHTTPSrv == nil {
		return nil
	}
	err := p.connectHTTPSrv.Shutdown(ctx)
	if err != nil {
		_ = p.connectHTTPSrv.Close()
	}
	return err
}

// WaitPassthrough waits for all active raw passthrough goroutines to finish.
func (p *connectProxy) WaitPassthrough() {
	p.passthroughWG.Wait()
}

// WaitHandoffs waits for all in-flight Hijack -> 200 -> chanLn.Enqueue handoffs to finish.
func (p *connectProxy) WaitHandoffs() {
	p.handoffWG.Wait()
}

// ShutdownInner closes chanListener and drains the shared internal MITM TLS HTTP server (forcing Close on timeout).
// Must ONLY be called after ShutdownOuter and WaitHandoffs have completed.
func (p *connectProxy) ShutdownInner(ctx context.Context) error {
	if p.mitmHTTPSrv == nil {
		return nil
	}
	err := p.mitmHTTPSrv.Shutdown(ctx)
	if err != nil {
		_ = p.mitmHTTPSrv.Close()
	}
	if p.chanLn != nil {
		_ = p.chanLn.Close()
	}
	return err
}

func (p *connectProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ProtoMajor >= 2 {
		http.Error(w, "HTTP/2 is not supported on plaintext CONNECT proxy", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handlePlainHTTPProxy(w, r)
}

func (p *connectProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
		http.Error(w, "CONNECT request must not contain a body", http.StatusBadRequest)
		return
	}

	rawAuthority := strings.TrimSpace(r.URL.Host)
	host, port, err := net.SplitHostPort(rawAuthority)
	if err != nil || host == "" || port == "" {
		http.Error(w, "invalid CONNECT target", http.StatusBadRequest)
		return
	}
	portNum, perr := strconv.Atoi(port)
	if perr != nil || portNum < 1 || portNum > 65535 {
		http.Error(w, "invalid CONNECT port", http.StatusBadRequest)
		return
	}

	// If Host header is present, require exact normalized (host, port) agreement with CONNECT target.
	if rHostHeader := strings.TrimSpace(r.Host); rHostHeader != "" {
		hh, hp, herr := net.SplitHostPort(rHostHeader)
		if herr != nil || normalizeDomain(hh) != normalizeDomain(host) || hp != port {
			http.Error(w, "CONNECT target and Host header mismatch", http.StatusBadRequest)
			return
		}
	}

	// Restrict BOTH intercepted and passthrough CONNECT tunnels strictly to port 443.
	if port != "443" {
		http.Error(w, "CONNECT is restricted to port 443", http.StatusForbidden)
		return
	}

	normHost := normalizeDomain(host)
	if p.ca.IsInterceptedHost(normHost) {
		p.handleConnectIntercept(w, r, normHost)
		return
	}

	if !p.allowPassthrough {
		http.Error(w, "proxy passthrough is disabled; host is not in mitm.intercept_domains", http.StatusForbidden)
		return
	}
	p.handleConnectPassthrough(w, r, host, port)
}

func (p *connectProxy) handleConnectIntercept(w http.ResponseWriter, r *http.Request, normHost string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	// Gate Hijack() and handoffWG.Add(1) under mu so Shutdown never misses a hijacked conn.
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	p.handoffWG.Add(1)
	p.mu.Unlock()
	defer p.handoffWG.Done()

	rawConn, rw, err := hj.Hijack()
	if err != nil {
		p.logger.Debug("mitm CONNECT hijack failed", "host", normHost, "err", err)
		return
	}

	if err := writeConnectEstablished(rawConn); err != nil {
		_ = rawConn.Close()
		return
	}

	bconn := &bufferedConn{
		Conn:         rawConn,
		r:            rw.Reader,
		expectedHost: normHost,
	}
	// Enqueue the RAW unwrapped *tls.Conn so net/http natively runs HandshakeContext and sets r.TLS.
	tlsConn := tls.Server(bconn, p.ca.TLSConfigForHost(normHost))

	enqueueCtx, cancel := context.WithTimeout(r.Context(), connectEnqueueTimeout)
	defer cancel()
	if err := p.chanLn.Enqueue(enqueueCtx, tlsConn); err != nil {
		_ = tlsConn.Close()
	}
}

func (p *connectProxy) handleConnectPassthrough(w http.ResponseWriter, r *http.Request, host, port string) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}

	// Pre-check literal IPs (including zoned IPv6 like fe80::1%lo) deterministically before dialing.
	if literalIP, err := netip.ParseAddr(host); err == nil {
		if ssrfErr := checkSSRFAddr(literalIP); ssrfErr != nil {
			http.Error(w, "target address blocked by SSRF policy", http.StatusForbidden)
			return
		}
	}

	// Gate passthrough tracking under mu before dialing/hijacking.
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	p.passthroughWG.Add(1)
	p.mu.Unlock()
	defer p.passthroughWG.Done()

	dialCtx, dialCancel := context.WithTimeout(p.passthroughCtx, passthroughDialTimeout)
	stopCancel := context.AfterFunc(r.Context(), dialCancel)
	upConn, err := p.dialContextFn(dialCtx, "tcp", net.JoinHostPort(host, port))
	stopCancel()
	dialCancel()
	if err != nil {
		if errors.Is(err, errSSRFBlocked) {
			http.Error(w, "target address blocked by SSRF policy", http.StatusForbidden)
			return
		}
		http.Error(w, "failed to connect to upstream host", http.StatusBadGateway)
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = upConn.Close()
		http.Error(w, "proxy shutting down", http.StatusServiceUnavailable)
		return
	}
	p.mu.Unlock()

	rawConn, rw, err := hj.Hijack()
	if err != nil {
		_ = upConn.Close()
		return
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		_ = rawConn.Close()
		_ = upConn.Close()
		return
	}
	p.activePassthrough[rawConn] = struct{}{}
	p.activePassthrough[upConn] = struct{}{}
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.activePassthrough, rawConn)
		delete(p.activePassthrough, upConn)
		p.mu.Unlock()
		_ = rawConn.Close()
		_ = upConn.Close()
	}()

	if err := writeConnectEstablished(rawConn); err != nil {
		return
	}

	clientConn := &bufferedConn{Conn: rawConn, r: rw.Reader}
	relayBidirectional(clientConn, upConn, passthroughIdleTimeout)
}

func (p *connectProxy) handlePlainHTTPProxy(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.URL.Scheme, "http") || r.URL.User != nil {
		http.Error(w, "unsupported proxy request", http.StatusBadRequest)
		return
	}

	urlHost, urlPort, ok := parseHTTPProxyHostPort(r.URL.Host)
	if !ok || urlHost == "" {
		http.Error(w, "invalid proxy target host", http.StatusBadRequest)
		return
	}
	if rHostRaw := strings.TrimSpace(r.Host); rHostRaw != "" {
		hHost, hPort, hOK := parseHTTPProxyHostPort(rHostRaw)
		if !hOK || hHost != urlHost || hPort != urlPort {
			http.Error(w, "request URL host and Host header mismatch", http.StatusBadRequest)
			return
		}
	}
	if urlPort != "80" {
		http.Error(w, "plain HTTP proxy requests are restricted to port 80", http.StatusForbidden)
		return
	}
	if !p.ca.IsInterceptedHost(urlHost) {
		http.Error(w, "host is not in mitm.intercept_domains", http.StatusForbidden)
		return
	}

	r2 := r.Clone(withExpectedHost(r.Context(), urlHost))
	r2.URL.Scheme = ""
	r2.URL.Host = ""
	r2.RequestURI = ""
	r2.Host = urlHost
	p.dispatcher.ServeHTTP(w, r2)
}

func parseHTTPProxyHostPort(raw string) (host, port string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(s); err == nil {
		portNum, perr := strconv.Atoi(p)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return "", "", false
		}
		norm := normalizeDomain(h)
		if norm == "" {
			return "", "", false
		}
		return norm, strconv.Itoa(portNum), true
	}
	if strings.Contains(s, ":") {
		return "", "", false
	}
	norm := normalizeDomain(s)
	if norm == "" {
		return "", "", false
	}
	return norm, "80", true
}

func writeConnectEstablished(conn net.Conn) error {
	if err := conn.SetWriteDeadline(time.Now().Add(connectWriteResponseTimeout)); err != nil {
		return err
	}
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return err
	}
	// CRITICAL: clear the write deadline immediately so keep-alive / long tunnels do not fail after 5s.
	return conn.SetWriteDeadline(time.Time{})
}

func relayBidirectional(a, b net.Conn, idleTimeout time.Duration) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		copyWithIdleDeadline(b, a, idleTimeout)
	}()
	go func() {
		defer wg.Done()
		copyWithIdleDeadline(a, b, idleTimeout)
	}()
	wg.Wait()
}

func copyWithIdleDeadline(dst, src net.Conn, idleTimeout time.Duration) {
	buf := make([]byte, 32*1024)
	for {
		_ = src.SetReadDeadline(time.Now().Add(idleTimeout))
		n, rerr := src.Read(buf)
		if n > 0 {
			_ = dst.SetWriteDeadline(time.Now().Add(idleTimeout))
			if _, werr := dst.Write(buf[:n]); werr != nil {
				_ = dst.Close()
				_ = src.Close()
				return
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if cw, ok := dst.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
					return
				}
			}
			_ = dst.Close()
			_ = src.Close()
			return
		}
	}
}
