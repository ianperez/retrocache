package mitm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/ianperez/retrocache/internal/config"
	"github.com/ianperez/retrocache/internal/provider/screenscraper"
)

// Status describes non-sensitive runtime MITM state exposed via /v1/stats.
type Status struct {
	Enabled             bool     `json:"enabled"`
	ConnectListenAddr   string   `json:"connect_listen_addr,omitempty"`
	DNSTLSListenAddr    string   `json:"dns_tls_listen_addr,omitempty"`
	CAFingerprintSHA256 string   `json:"ca_fingerprint_sha256,omitempty"`
	InterceptDomains    []string `json:"intercept_domains,omitempty"`
	AllowPassthrough    bool     `json:"allow_passthrough"`
}

// Manager orchestrates the local Root CA, Mode 1 (CONNECT proxy), and Mode 2 (DNS-TLS listener).
type Manager struct {
	cfg          *config.Config
	ca           *CA
	connectProxy *connectProxy
	dnsTLS       *dnsTLSServer
	logger       *slog.Logger
	errCh        chan error

	shutdownOnce sync.Once
	shutdownErr  error
}

// NewManager initializes the Root CA (loading or generating it) and constructs configured MITM listeners.
func NewManager(cfg *config.Config, ss *screenscraper.Service, logger *slog.Logger) (*Manager, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg == nil {
		return nil, fmt.Errorf("nil config")
	}
	if !cfg.MITM.Enabled {
		return nil, fmt.Errorf("mitm is disabled in config")
	}
	if ss == nil {
		return nil, fmt.Errorf("screenscraper service is required for MITM manager")
	}

	ca, err := LoadOrCreateCA(cfg.MITM.CADir, cfg.MITM.InterceptDomains, logger)
	if err != nil {
		return nil, fmt.Errorf("initialize MITM CA: %w", err)
	}

	dispatcher := newDispatcher(ca, ss, logger)
	m := &Manager{
		cfg:    cfg,
		ca:     ca,
		logger: logger,
		errCh:  make(chan error, 4),
	}

	if addr := strings.TrimSpace(cfg.MITM.ConnectListen); addr != "" {
		m.connectProxy = newConnectProxy(addr, ca, dispatcher, cfg.MITM.AllowPassthrough, cfg.MITM.UpstreamDNS, logger)
	}
	if addr := strings.TrimSpace(cfg.MITM.DNSTLSListen); addr != "" {
		m.dnsTLS = newDNSTLSServer(addr, ca, dispatcher, logger)
	}
	if m.connectProxy == nil && m.dnsTLS == nil {
		return nil, fmt.Errorf("mitm.enabled is true but neither connect_listen_addr nor dns_tls_listen_addr is set")
	}

	return m, nil
}

// Start synchronously binds configured listeners and starts serving. If Mode 2 fails to bind
// after Mode 1 succeeded, Mode 1 is cleanly torn down before returning the error.
func (m *Manager) Start() error {
	m.emitStartupWarnings()

	if m.connectProxy != nil {
		if err := m.connectProxy.Start(m.errCh); err != nil {
			return err
		}
	}
	if m.dnsTLS != nil {
		if err := m.dnsTLS.Start(m.errCh); err != nil {
			if m.connectProxy != nil {
				cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				m.connectProxy.BeginShutdown()
				_ = m.connectProxy.ShutdownOuter(cleanCtx)
				m.connectProxy.WaitPassthrough()
				m.connectProxy.WaitHandoffs()
				_ = m.connectProxy.ShutdownInner(cleanCtx)
			}
			return err
		}
	}

	m.logger.Info("MITM proxy started",
		"connect_listen_addr", m.ConnectAddr(),
		"dns_tls_listen_addr", m.DNSTLSAddr(),
		"ca_fingerprint_sha256", m.ca.FingerprintSHA256(),
		"intercept_domains", m.ca.InterceptDomains(),
		"allow_passthrough", m.cfg.MITM.AllowPassthrough,
	)
	return nil
}

func (m *Manager) emitStartupWarnings() {
	if m.dnsTLS != nil && strings.TrimSpace(m.cfg.MITM.UpstreamDNS) == "" {
		m.logger.Warn("MITM DNS-override TLS listener is enabled without mitm.upstream_dns; set mitm.upstream_dns (e.g. 1.1.1.1:53) to prevent DNS loops when using Pi-hole/router overrides")
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			m.logger.Warn("proxy environment variable is set while MITM is enabled; ensure RetroCache does not route its own outbound requests back into itself", "env", k)
			break
		}
	}
	if !m.cfg.HasServerScreenScraperCreds() {
		m.logger.Warn("MITM is enabled without server-side ScreenScraper dev/user credentials; upstream cache misses will require client-supplied credentials")
	}
}

// Err returns a buffered channel delivering fatal background listener errors (never closed).
func (m *Manager) Err() <-chan error {
	return m.errCh
}

// CertPEM returns a defensive copy of the Root CA public certificate PEM.
func (m *Manager) CertPEM() []byte {
	if m == nil || m.ca == nil {
		return nil
	}
	return m.ca.CertPEM()
}

// CA returns the managed Root CA instance.
func (m *Manager) CA() *CA {
	if m == nil {
		return nil
	}
	return m.ca
}

// ConnectAddr returns the bound Mode 1 CONNECT listener address (empty if Mode 1 is disabled).
func (m *Manager) ConnectAddr() string {
	if m == nil || m.connectProxy == nil {
		return ""
	}
	return m.connectProxy.Addr()
}

// DNSTLSAddr returns the bound Mode 2 DNS-TLS listener address (empty if Mode 2 is disabled).
func (m *Manager) DNSTLSAddr() string {
	if m == nil || m.dnsTLS == nil {
		return ""
	}
	return m.dnsTLS.Addr()
}

// Status returns non-sensitive MITM runtime state for /v1/stats.
func (m *Manager) Status() Status {
	if m == nil || m.ca == nil {
		return Status{Enabled: false}
	}
	return Status{
		Enabled:             true,
		ConnectListenAddr:   m.ConnectAddr(),
		DNSTLSListenAddr:    m.DNSTLSAddr(),
		CAFingerprintSHA256: m.ca.FingerprintSHA256(),
		InterceptDomains:    m.ca.InterceptDomains(),
		AllowPassthrough:    m.cfg.MITM.AllowPassthrough,
	}
}

// Shutdown performs a race-free ordered shutdown of all MITM listeners and active tunnels:
//  1. Mark CONNECT proxy closed under mutex, cancel passthrough dials, and close active passthrough conns.
//  2. Concurrently drain outer CONNECT server, Mode 2 DNS-TLS server, passthrough goroutines, and in-flight handoffs.
//  3. Only after Step 2 completes (zero future chanListener enqueues), drain internal MITM TLS server.
func (m *Manager) Shutdown(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.shutdownOnce.Do(func() {
		var errs []error
		var errMu sync.Mutex
		addErr := func(err error) {
			if err != nil {
				errMu.Lock()
				errs = append(errs, err)
				errMu.Unlock()
			}
		}

		// Step 1: Prevent any new hijacks/passthroughs and tear down active passthrough tunnels.
		if m.connectProxy != nil {
			m.connectProxy.BeginShutdown()
		}

		// Step 2: Concurrently drain outer CONNECT server, DNS-TLS server, passthroughs, and handoffs.
		var wg sync.WaitGroup
		if m.connectProxy != nil {
			wg.Add(3)
			go func() {
				defer wg.Done()
				addErr(m.connectProxy.ShutdownOuter(ctx))
			}()
			go func() {
				defer wg.Done()
				m.connectProxy.WaitPassthrough()
			}()
			go func() {
				defer wg.Done()
				m.connectProxy.WaitHandoffs()
			}()
		}
		if m.dnsTLS != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				addErr(m.dnsTLS.Shutdown(ctx))
			}()
		}
		wg.Wait()

		// Step 3: Drain internal MITM TLS server (safe now that zero future Enqueue calls can happen).
		if m.connectProxy != nil {
			addErr(m.connectProxy.ShutdownInner(ctx))
		}

		m.shutdownErr = errors.Join(errs...)
	})
	return m.shutdownErr
}
