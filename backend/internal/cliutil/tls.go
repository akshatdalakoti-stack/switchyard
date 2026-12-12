// Package cliutil holds small helpers shared by the command-line tools
// (seed, loadtest).
package cliutil

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
)

// TLSConfig returns a TLS configuration that trusts the system roots plus,
// if caFile is set, the PEM certificates in it. That lets the tools talk to
// a deployment whose certificate comes from a private CA (Caddy's local CA
// when rehearsing with DOMAIN=localhost) without disabling verification.
func TLSConfig(caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile == "" {
		return cfg, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read CA certificate: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("%s contains no PEM certificate", caFile)
	}
	cfg.RootCAs = pool
	return cfg, nil
}
