package transport_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sahil-shubham/bhatti/pkg/cluster/transport"
)

func certificate(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatal("invalid certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func TestClusterPKI(t *testing.T) {
	ca := newCA(t, "test-id")
	certPEM, keyPEM, err := ca.PEM()
	if err != nil {
		t.Fatal(err)
	}
	root := certificate(t, certPEM)
	rootKey, ok := root.PublicKey.(*ecdsa.PublicKey)
	if !ok || rootKey.Curve != elliptic.P256() || !root.IsCA || root.Subject.CommonName != "bhatti cluster test-id" {
		t.Fatalf("unexpected root identity: %v, %T", root.Subject, root.PublicKey)
	}
	if err := root.CheckSignatureFrom(root); err != nil {
		t.Fatal(err)
	}
	fp := sha256.Sum256(root.Raw)
	loaded, err := transport.LoadCA(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	if want := hex.EncodeToString(fp[:]); ca.Fingerprint() != want || loaded.Fingerprint() != want {
		t.Fatal("fingerprint does not pin the root DER")
	}
	_, wrongKey, err := newCA(t, "other").PEM()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := transport.LoadCA(certPEM, wrongKey); err == nil {
		t.Fatal("loaded a CA with an unrelated signing key")
	}

	_, csrDER, err := transport.NewNodeKey("requested-name")
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		t.Fatal(err)
	}
	if csr.Subject.CommonName != "requested-name" {
		t.Fatalf("CSR common name = %q", csr.Subject.CommonName)
	}
	leafPEM, err := loaded.Sign(csrDER, "approved-name", "witness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	leaf := certificate(t, leafPEM)
	if leaf.IsCA || leaf.Subject.CommonName != "approved-name" || !slices.Equal(leaf.Subject.OrganizationalUnit, []string{"witness"}) {
		t.Fatalf("unexpected issuance identity: %v", leaf.Subject)
	}
	if len(leaf.URIs) != 1 || leaf.URIs[0].String() != "bhatti://node/approved-name" {
		t.Fatalf("unexpected URI SAN: %v", leaf.URIs)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
			t.Fatalf("verify usage %v: %v", usage, err)
		}
	}
	csrDER[len(csrDER)-1] ^= 1
	if _, err := ca.Sign(csrDER, "approved-name", "member", time.Hour); err == nil {
		t.Fatal("signed a CSR whose proof of possession was changed")
	}
}

func TestJoinTokenRoundTripAndTamper(t *testing.T) {
	fp := newCA(t, "token").Fingerprint()
	addrs := []string{"127.0.0.1:7443", "[::1]:7443"}
	token, hash, err := transport.NewJoinToken(fp, addrs, "witness", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := transport.ParseJoinToken(token)
	if err != nil {
		t.Fatal(err)
	}
	if tok.CAFP != fp || tok.Role != "witness" || !slices.Equal(tok.Addrs, addrs) || time.Until(tok.ExpiresAt) < 59*time.Minute {
		t.Fatalf("unexpected token metadata: fingerprint %q, role %q, addrs %v, expiry %v", tok.CAFP, tok.Role, tok.Addrs, tok.ExpiresAt)
	}
	estr, ok := strings.CutPrefix(token, "bhtj_")
	if !ok {
		t.Fatal("missing join token prefix")
	}
	payload, err := base64.RawURLEncoding.DecodeString(estr)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(payload, &fields); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"secret", "ca_fp", "addrs", "role", "exp"} {
		if _, ok := fields[field]; !ok {
			t.Errorf("missing token field %q", field)
		}
	}
	raw, err := base64.RawURLEncoding.DecodeString(tok.Secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret must be 32 raw bytes: length %d, err %v", len(raw), err)
	}
	want := sha256.Sum256(raw)
	if got, err := transport.HashJoinSecret(tok.Secret); err != nil || got != hash || hash != hex.EncodeToString(want[:]) {
		t.Fatal("issuer and verifier must hash the same raw secret")
	}

	encode := func(v transport.JoinToken) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return "bhtj_" + base64.RawURLEncoding.EncodeToString(data)
	}
	changed := tok
	changed.ExpiresAt = time.Unix(1, 0)
	if _, err := transport.ParseJoinToken(encode(changed)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired token: %v", err)
	}
	changed = tok
	changed.Secret = "short"
	for _, input := range []string{"invalid_" + estr, token + "!", encode(changed)} {
		if _, err := transport.ParseJoinToken(input); err == nil {
			t.Fatal("accepted malformed join token")
		}
	}
	// The token has no signing key: a changed but well-formed bearer secret
	// must be rejected by the server's lookup, not by unauthenticated parsing.
	raw[0] ^= 1
	changed.Secret = base64.RawURLEncoding.EncodeToString(raw)
	parsed, err := transport.ParseJoinToken(encode(changed))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := transport.HashJoinSecret(parsed.Secret); err != nil || got == hash {
		t.Fatal("tampered token must not match the stored secret hash")
	}
}
