package mitm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// dnsTLSServer implements Mode 2: a direct TLS listener intended for Pi-hole/router DNS overrides.
type dnsTLSServer struct {
	listenAddr string
	ln         net.Listener
	httpSrv    *http.Server
}

func newDNSTLSServer(listenAddr string, ca *CA, dispatcher http.Handler, logger *slog.Logger) *dnsTLSServer {
	if logger == nil {
		logger = slog.Default()
	}
	return &dnsTLSServer{
		listenAddr: listenAddr,
		httpSrv: &http.Server{
			Addr:              listenAddr,
			Handler:           dispatcher,
			TLSConfig:         ca.TLSConfig(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
			ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelDebug),
		},
	}
}

// Start synchronously binds the TCP listener and serves TLS using the CA's SNI-allowlisted GetCertificate.
func (s *dnsTLSServer) Start(errCh chan<- error) error {
	ln, err := net.Listen("tcp", s.listenAddr)
	if err != nil {
		return fmt.Errorf("bind MITM DNS-TLS listener on %q: %w", s.listenAddr, err)
	}
	s.ln = ln
	go func() {
		if err := s.httpSrv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			select {
			case errCh <- fmt.Errorf("mitm DNS-TLS server failed: %w", err):
			default:
			}
		}
	}()
	return nil
}

// Addr returns the bound listener address, or the configured address if not started.
func (s *dnsTLSServer) Addr() string {
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.listenAddr
}

// Shutdown gracefully drains the DNS-TLS HTTP server, forcing Close if ctx expires.
func (s *dnsTLSServer) Shutdown(ctx context.Context) error {
	if s.httpSrv == nil {
		return nil
	}
	err := s.httpSrv.Shutdown(ctx)
	if err != nil {
		_ = s.httpSrv.Close()
	}
	return err
}
