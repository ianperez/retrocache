package mitm

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

const (
	// CertFilename is the PEM-encoded public Root CA certificate filename inside ca_dir.
	CertFilename = "retrocache-ca.crt"
	// KeyFilename is the PEM-encoded Root CA private key filename inside ca_dir (0600).
	KeyFilename = "retrocache-ca.key"

	caValidityDuration   = 10 * 365 * 24 * time.Hour // 10 years
	leafValidityDuration = 30 * 24 * time.Hour       // 30 days
	leafRenewWindow      = 24 * time.Hour            // Renew cached leaf when <24h left
)

// CA manages the local RetroCache Root CA and mints short-lived ECDSA P-256 leaf certificates
// strictly for configured intercept_domains.
type CA struct {
	certPath         string
	keyPath          string
	cert             *x509.Certificate
	signer           crypto.Signer
	certPEM          []byte
	fingerprintHex   string
	interceptDomains map[string]struct{}
	logger           *slog.Logger
	nowFunc          func() time.Time

	mu     sync.RWMutex
	leaves map[string]*tls.Certificate
	sf     singleflight.Group
}

// LoadCA loads an existing Root CA from caDir strictly read-only (never generating files).
func LoadCA(caDir string, interceptDomains []string, logger *slog.Logger) (*CA, error) {
	if logger == nil {
		logger = slog.Default()
	}
	dir := strings.TrimSpace(caDir)
	if dir == "" {
		return nil, fmt.Errorf("mitm.ca_dir must not be empty")
	}
	certPath := filepath.Join(dir, CertFilename)
	keyPath := filepath.Join(dir, KeyFilename)
	return loadExistingCA(certPath, keyPath, interceptDomains, logger, time.Now)
}

// LoadOrCreateCA loads an existing Root CA from caDir, or atomically generates a new ECDSA P-256
// Root CA if neither cert nor key exists. Fails fast if only one file exists (never clobbering partial state).
func LoadOrCreateCA(caDir string, interceptDomains []string, logger *slog.Logger) (*CA, error) {
	if logger == nil {
		logger = slog.Default()
	}
	dir := strings.TrimSpace(caDir)
	if dir == "" {
		return nil, fmt.Errorf("mitm.ca_dir must not be empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create mitm ca_dir %q: %w", dir, err)
	}

	certPath := filepath.Join(dir, CertFilename)
	keyPath := filepath.Join(dir, KeyFilename)

	_, certErr := os.Stat(certPath)
	_, keyErr := os.Stat(keyPath)
	certExists := certErr == nil
	keyExists := keyErr == nil

	if certErr != nil && !os.IsNotExist(certErr) {
		return nil, fmt.Errorf("stat CA certificate %q: %w", certPath, certErr)
	}
	if keyErr != nil && !os.IsNotExist(keyErr) {
		return nil, fmt.Errorf("stat CA private key %q: %w", keyPath, keyErr)
	}

	if certExists && keyExists {
		return loadExistingCA(certPath, keyPath, interceptDomains, logger, time.Now)
	}
	if certExists != keyExists {
		return nil, fmt.Errorf("partial MITM CA state in %q (cert_exists=%v key_exists=%v); refusing to overwrite — restore missing file or remove both to regenerate", dir, certExists, keyExists)
	}

	return createAndPersistCA(dir, certPath, keyPath, interceptDomains, logger, time.Now)
}

func loadExistingCA(certPath, keyPath string, interceptDomains []string, logger *slog.Logger, nowFunc func() time.Time) (*CA, error) {
	certPEM, err := os.ReadFile(certPath)
	if err != nil {
		return nil, fmt.Errorf("read CA cert %q: %w", certPath, err)
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read CA key %q: %w", keyPath, err)
	}

	if info, serr := os.Stat(keyPath); serr == nil && info.Mode().Perm()&0o077 != 0 {
		logger.Warn("MITM Root CA private key has overly permissive permissions; recommend chmod 0600",
			"path", keyPath, "mode", fmt.Sprintf("%04o", info.Mode().Perm()))
	}

	certBlock, _ := pem.Decode(certPEM)
	if certBlock == nil || certBlock.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("invalid PEM certificate in %q", certPath)
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse CA certificate %q: %w", certPath, err)
	}

	signer, err := parsePrivateKeySigner(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("parse CA private key %q: %w", keyPath, err)
	}

	// Verify keypair match via standard tls.X509KeyPair.
	if _, err := tls.X509KeyPair(certPEM, keyPEM); err != nil {
		return nil, fmt.Errorf("CA cert/key mismatch: %w", err)
	}
	if !cert.BasicConstraintsValid || !cert.IsCA {
		return nil, fmt.Errorf("certificate in %q is not a valid CA (BasicConstraintsValid=%v IsCA=%v)", certPath, cert.BasicConstraintsValid, cert.IsCA)
	}
	if cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
		return nil, fmt.Errorf("CA certificate in %q lacks KeyUsageCertSign", certPath)
	}
	now := nowFunc().UTC()
	if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, fmt.Errorf("CA certificate in %q is not valid at current time (not_before=%s not_after=%s)",
			certPath, cert.NotBefore.Format(time.RFC3339), cert.NotAfter.Format(time.RFC3339))
	}

	return newCA(certPath, keyPath, cert, signer, certPEM, interceptDomains, logger, nowFunc), nil
}

func createAndPersistCA(dir, certPath, keyPath string, interceptDomains []string, logger *slog.Logger, nowFunc func() time.Time) (*CA, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ECDSA P-256 CA key: %w", err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return nil, fmt.Errorf("generate CA serial: %w", err)
	}
	ski, err := computeSubjectKeyID(priv.Public())
	if err != nil {
		return nil, fmt.Errorf("compute CA subject key id: %w", err)
	}

	now := nowFunc().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   "RetroCache Local Root CA",
			Organization: []string{"RetroCache"},
		},
		NotBefore:             now.Add(-24 * time.Hour),
		NotAfter:              now.Add(caValidityDuration),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		SubjectKeyId:          ski,
	}

	derBytes, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, priv.Public(), priv)
	if err != nil {
		return nil, fmt.Errorf("create CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(derBytes)
	if err != nil {
		return nil, fmt.Errorf("parse generated CA certificate: %w", err)
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal CA private key: %w", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derBytes})

	// Write temp files INSIDE caDir (avoiding EXDEV across /tmp tmpfs and /data/ca in Docker),
	// committing .key (0600) strictly before .crt (0644), rolling back .key if .crt rename fails.
	if err := writeAtomicFile(dir, keyPath, keyPEM, 0o600); err != nil {
		return nil, fmt.Errorf("write CA private key: %w", err)
	}
	if err := writeAtomicFile(dir, certPath, certPEM, 0o644); err != nil {
		_ = os.Remove(keyPath)
		return nil, fmt.Errorf("write CA certificate: %w", err)
	}

	ca := newCA(certPath, keyPath, cert, priv, certPEM, interceptDomains, logger, nowFunc)
	logger.Info("initialized new MITM local Root CA",
		"subject", cert.Subject.CommonName,
		"fingerprint_sha256", ca.fingerprintHex,
		"not_after", cert.NotAfter.Format(time.RFC3339),
	)
	return ca, nil
}

func newCA(
	certPath, keyPath string,
	cert *x509.Certificate,
	signer crypto.Signer,
	certPEM []byte,
	interceptDomains []string,
	logger *slog.Logger,
	nowFunc func() time.Time,
) *CA {
	sum := sha256.Sum256(cert.Raw)
	domSet := make(map[string]struct{}, len(interceptDomains))
	for _, d := range interceptDomains {
		if norm := normalizeDomain(d); norm != "" {
			domSet[norm] = struct{}{}
		}
	}
	return &CA{
		certPath:         certPath,
		keyPath:          keyPath,
		cert:             cert,
		signer:           signer,
		certPEM:          bytes.Clone(certPEM),
		fingerprintHex:   hex.EncodeToString(sum[:]),
		interceptDomains: domSet,
		logger:           logger,
		nowFunc:          nowFunc,
		leaves:           make(map[string]*tls.Certificate),
	}
}

// CertPEM returns a defensive copy of the PEM-encoded public Root CA certificate.
func (c *CA) CertPEM() []byte {
	return bytes.Clone(c.certPEM)
}

// CertPath returns the on-disk path of the Root CA certificate.
func (c *CA) CertPath() string { return c.certPath }

// KeyPath returns the on-disk path of the Root CA private key.
func (c *CA) KeyPath() string { return c.keyPath }

// FingerprintSHA256 returns the lowercase hex SHA-256 fingerprint of the Root CA DER bytes.
func (c *CA) FingerprintSHA256() string { return c.fingerprintHex }

// Subject returns the Root CA subject CommonName.
func (c *CA) Subject() string { return c.cert.Subject.CommonName }

// NotBefore returns the Root CA validity start time (UTC).
func (c *CA) NotBefore() time.Time { return c.cert.NotBefore.UTC() }

// NotAfter returns the Root CA validity end time (UTC).
func (c *CA) NotAfter() time.Time { return c.cert.NotAfter.UTC() }

// InterceptDomains returns a sorted slice of normalized allowlisted hostnames.
func (c *CA) InterceptDomains() []string {
	out := make([]string, 0, len(c.interceptDomains))
	for d := range c.interceptDomains {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// IsInterceptedHost reports whether host (after lowercasing and trimming trailing '.') is in the allowlist.
func (c *CA) IsInterceptedHost(host string) bool {
	if c == nil {
		return false
	}
	_, ok := c.interceptDomains[normalizeDomain(host)]
	return ok
}

// GetCertificate implements tls.Config.GetCertificate, strictly rejecting any SNI outside intercept_domains.
func (c *CA) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if hello == nil {
		return nil, errors.New("missing TLS ClientHello")
	}
	host := normalizeDomain(hello.ServerName)
	if host == "" {
		return nil, errors.New("TLS handshake rejected: missing SNI")
	}
	return c.leafCertForHost(host)
}

// TLSConfig returns a hardened TLS config for the direct DNS-override TLS listener (H2 + HTTP/1.1).
func (c *CA) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: c.GetCertificate,
		NextProtos:     []string{"h2", "http/1.1"},
	}
}

// TLSConfigForHost returns a hardened HTTP/1.1 TLS config bound to a specific CONNECT target host.
// Empty SNI falls back to expectedHost for legacy clients; any non-empty SNI differing from
// expectedHost is rejected to prevent CONNECT-host vs SNI smuggling.
func (c *CA) TLSConfigForHost(expectedHost string) *tls.Config {
	want := normalizeDomain(expectedHost)
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			sni := ""
			if hello != nil {
				sni = normalizeDomain(hello.ServerName)
			}
			if sni != "" && sni != want {
				return nil, fmt.Errorf("TLS SNI %q does not match CONNECT host %q", sni, want)
			}
			return c.leafCertForHost(want)
		},
	}
}

func (c *CA) leafCertForHost(host string) (*tls.Certificate, error) {
	// Strict allowlist check BEFORE singleflight so cache size is inherently bounded to len(interceptDomains).
	if !c.IsInterceptedHost(host) {
		return nil, fmt.Errorf("refusing to mint certificate for non-allowlisted host %q", host)
	}

	now := c.nowFunc().UTC()
	if !now.Before(c.cert.NotAfter) {
		return nil, fmt.Errorf("MITM Root CA has expired (%s)", c.cert.NotAfter.Format(time.RFC3339))
	}

	if cached := c.getValidCachedLeaf(host, now); cached != nil {
		return cached, nil
	}

	val, err, _ := c.sf.Do(host, func() (any, error) {
		nowInner := c.nowFunc().UTC()
		if !nowInner.Before(c.cert.NotAfter) {
			return nil, fmt.Errorf("MITM Root CA has expired (%s)", c.cert.NotAfter.Format(time.RFC3339))
		}
		if cached := c.getValidCachedLeaf(host, nowInner); cached != nil {
			return cached, nil
		}

		leaf, err := c.mintLeafCert(host, nowInner)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.leaves[host] = leaf
		c.mu.Unlock()
		return leaf, nil
	})
	if err != nil {
		return nil, err
	}
	return val.(*tls.Certificate), nil
}

func (c *CA) getValidCachedLeaf(host string, now time.Time) *tls.Certificate {
	c.mu.RLock()
	cached := c.leaves[host]
	c.mu.RUnlock()
	if cached == nil || cached.Leaf == nil {
		return nil
	}
	notAfter := cached.Leaf.NotAfter
	if !now.Before(notAfter) {
		return nil
	}
	// Renew when within leafRenewWindow of expiry ONLY if the Root CA still has room beyond notAfter
	// (preventing a renewal spin on every handshake during the Root CA's final 24 hours).
	if notAfter.Before(c.cert.NotAfter) && !now.Add(leafRenewWindow).Before(notAfter) {
		return nil
	}
	return cached
}

func (c *CA) mintLeafCert(host string, now time.Time) (*tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate leaf key for %q: %w", host, err)
	}
	serial, err := randomSerialNumber()
	if err != nil {
		return nil, fmt.Errorf("generate leaf serial for %q: %w", host, err)
	}
	ski, err := computeSubjectKeyID(priv.Public())
	if err != nil {
		return nil, fmt.Errorf("compute leaf SKI for %q: %w", host, err)
	}

	notAfter := now.Add(leafValidityDuration)
	if notAfter.After(c.cert.NotAfter) {
		notAfter = c.cert.NotAfter
	}

	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: host,
		},
		NotBefore:             now.Add(-12 * time.Hour),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature, // RFC 5480: do NOT set KeyUsageKeyEncipherment on ECDSA
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  false,
		DNSNames:              []string{host},
		SubjectKeyId:          ski,
	}
	if len(c.cert.SubjectKeyId) > 0 {
		tmpl.AuthorityKeyId = c.cert.SubjectKeyId
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, priv.Public(), c.signer)
	if err != nil {
		return nil, fmt.Errorf("sign leaf certificate for %q: %w", host, err)
	}
	parsedLeaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse signed leaf certificate for %q: %w", host, err)
	}

	// Serve leaf cert only (omit self-signed Root CA from TLS chain per RFC 8446 §4.4.2).
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
		Leaf:        parsedLeaf,
	}, nil
}

func randomSerialNumber() (*big.Int, error) {
	// Strictly positive 127-bit serial in [1, 2^127-1].
	limit := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 127), big.NewInt(1))
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, err
	}
	return n.Add(n, big.NewInt(1)), nil
}

func computeSubjectKeyID(pub crypto.PublicKey) ([]byte, error) {
	// RFC 7093 method 1: truncated SHA-256 (160 bits / 20 bytes) of SubjectPublicKeyInfo DER.
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(spki)
	return sum[:20], nil
}

func parsePrivateKeySigner(keyPEM []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM block found")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if s, ok := k.(crypto.Signer); ok {
			return s, nil
		}
		return nil, fmt.Errorf("unsupported PKCS#8 key type %T", k)
	}
	if k, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("unsupported private key format (expected PKCS#8, SEC1 EC, or PKCS#1 RSA)")
}

func writeAtomicFile(dir, dstPath string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(dir, ".retrocache-ca-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func normalizeDomain(host string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
}
