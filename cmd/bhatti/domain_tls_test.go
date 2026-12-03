package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg"
)

// writePair writes a self-signed certificate with common name cn, and its key,
// to dir/<file>.crt and dir/<file>.key, stamped with mtime.
func writePair(t *testing.T, dir, file, cn string, mtime time.Time) (certPath, keyPath string) {
	t.Helper()
	certPath, keyPath = filepath.Join(dir, file+".crt"), filepath.Join(dir, file+".key")
	writeCert(t, certPath, keyPath, cn, mtime)
	return certPath, keyPath
}

func writeCert(t *testing.T, certPath, keyPath, cn string, mtime time.Time) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, certPath, "CERTIFICATE", der, mtime)
	writePEM(t, keyPath, "EC PRIVATE KEY", keyDER, mtime)
}

func writePEM(t *testing.T, path, typ string, der []byte, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func commonName(t *testing.T, c *tls.Certificate) string {
	t.Helper()
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf.Subject.CommonName
}

// A renewal on disk is served from the next check on, without a restart; a
// renewal caught half-written keeps the old certificate until it is whole.
func TestCertFileReloadsRenewal(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Now().Add(-time.Hour)
	certPath, keyPath := writePair(t, dir, "wild", "first", t0)
	c, err := loadCertFile(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()

	writeCert(t, certPath, keyPath, "renewed", t0.Add(time.Minute))
	if got := commonName(t, c.get(now)); got != "first" {
		t.Fatalf("within the check interval: %s, want first", got)
	}
	now = now.Add(certCheckInterval)
	if got := commonName(t, c.get(now)); got != "renewed" {
		t.Fatalf("after the check interval: %s, want renewed", got)
	}

	// Half-written: a new certificate beside the old key.
	otherCert, _ := writePair(t, dir, "other", "next", t0)
	data, err := os.ReadFile(otherCert)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(certPath, t0.Add(2*time.Minute), t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(certCheckInterval)
	if got := commonName(t, c.get(now)); got != "renewed" {
		t.Fatalf("mismatched pair on disk: %s, want renewed kept", got)
	}

	writeCert(t, certPath, keyPath, "whole", t0.Add(3*time.Minute))
	now = now.Add(certCheckInterval)
	if got := commonName(t, c.get(now)); got != "whole" {
		t.Fatalf("after the pair is whole again: %s, want whole", got)
	}
}

// Each name gets its own domain's certificate: an API host exactly, an alias
// by the longest zone it falls in, anything else the first domain's.
func TestDomainTLSPicksCertificateByServerName(t *testing.T) {
	dir := t.TempDir()
	var domains []pkg.DomainConfig
	for _, d := range []struct{ api, zone string }{{"api.a.sh", "a.sh"}, {"api.b.dev", "b.dev"}, {"api.edge.a.sh", "edge.a.sh"}} {
		certPath, keyPath := writePair(t, dir, d.zone, d.zone, time.Now())
		domains = append(domains, pkg.DomainConfig{APIHost: d.api, ProxyZone: d.zone, TLSCert: certPath, TLSKey: keyPath})
	}
	dt, err := newDomainTLS(domains, dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"api.b.dev":       "b.dev",
		"app.b.dev":       "b.dev",
		"API.B.DEV.":      "b.dev",
		"app.a.sh":        "a.sh",
		"app.edge.a.sh":   "edge.a.sh",
		"api.edge.a.sh":   "edge.a.sh",
		"elsewhere.local": "a.sh",
		"":                "a.sh",
	} {
		c, err := dt.GetCertificate(&tls.ClientHelloInfo{ServerName: name})
		if err != nil {
			t.Fatalf("%q: %v", name, err)
		}
		if got := commonName(t, c); got != want {
			t.Errorf("%q: served %s's certificate, want %s's", name, got, want)
		}
	}
}
