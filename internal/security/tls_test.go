package security

import (
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureTLSCertGeneratesSANsAndReloads(t *testing.T) {
	dir := t.TempDir()
	certPath := filepath.Join(dir, "lan.crt")
	keyPath := filepath.Join(dir, "lan.key")

	cert, err := EnsureTLSCert(certPath, keyPath)
	if err != nil {
		t.Fatalf("EnsureTLSCert: %v", err)
	}
	if len(cert.Certificate) == 0 {
		t.Fatal("expected a certificate")
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	if len(leaf.DNSNames) == 0 || leaf.DNSNames[0] != "localhost" {
		t.Fatalf("expected localhost SAN, got %v", leaf.DNSNames)
	}
	foundLoopback := false
	for _, ip := range leaf.IPAddresses {
		if ip.IsLoopback() {
			foundLoopback = true
		}
	}
	if !foundLoopback {
		t.Fatalf("expected loopback IP SAN, got %v", leaf.IPAddresses)
	}
	for _, usage := range leaf.ExtKeyUsage {
		if usage != x509.ExtKeyUsageServerAuth {
			t.Fatalf("unexpected extended key usage %v", leaf.ExtKeyUsage)
		}
	}

	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("stat key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected key mode 0600, got %o", perm)
	}

	reloaded, err := EnsureTLSCert(certPath, keyPath)
	if err != nil {
		t.Fatalf("reload EnsureTLSCert: %v", err)
	}
	leaf2, err := x509.ParseCertificate(reloaded.Certificate[0])
	if err != nil {
		t.Fatalf("parse reloaded certificate: %v", err)
	}
	if leaf2.SerialNumber.Cmp(leaf.SerialNumber) != 0 {
		t.Fatal("expected the persisted certificate to be reused")
	}
}

func TestEnsureTLSCertEphemeral(t *testing.T) {
	cert, err := EnsureTLSCert("", "")
	if err != nil {
		t.Fatalf("EnsureTLSCert ephemeral: %v", err)
	}
	if len(cert.Certificate) == 0 {
		t.Fatal("expected an in-memory certificate")
	}
}
