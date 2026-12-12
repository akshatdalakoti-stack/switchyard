package cliutil

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTLSConfig(t *testing.T) {
	t.Parallel()
	cfg, err := TLSConfig("")
	if err != nil || cfg.RootCAs != nil {
		t.Fatalf("no CA file: want system roots (nil pool), got %v, %v", cfg.RootCAs, err)
	}
	if _, err := TLSConfig(filepath.Join(t.TempDir(), "missing.pem")); err == nil {
		t.Fatal("missing file accepted")
	}
	junk := filepath.Join(t.TempDir(), "junk.pem")
	if err := os.WriteFile(junk, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := TLSConfig(junk); err == nil {
		t.Fatal("a file without certificates was accepted")
	}
}
