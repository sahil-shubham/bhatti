package transport

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"time"
)

const (
	caLifetime = 10 * 365 * 24 * time.Hour
	clockSkew  = 5 * time.Minute
)

type CA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

func NewCA(clusterID string) (*CA, error) {
	if clusterID == "" {
		return nil, errors.New("cluster ID is required")
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:          serialNumber(),
		Subject:               pkix.Name{CommonName: "bhatti cluster " + clusterID},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(caLifetime),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("create cluster CA: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("parse cluster CA: %w", err)
	}
	return &CA{cert: cert, key: key}, nil
}

// PEM exports the signing identity. The key must be kept private to the issuer.
func (ca *CA) PEM() (certPEM, keyPEM []byte, err error) {
	keyPEM, err = encodeKey(ca.key)
	if err != nil {
		return nil, nil, err
	}
	return certificatePEM(ca.cert.Raw), keyPEM, nil
}

func LoadCA(certPEM, keyPEM []byte) (*CA, error) {
	cert, err := parseRoot(certPEM)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(keyPEM)
	if block == nil || block.Type != "EC PRIVATE KEY" {
		return nil, errors.New("invalid cluster CA key PEM")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse cluster CA key: %w", err)
	}
	if !key.PublicKey.Equal(cert.PublicKey) {
		return nil, errors.New("cluster CA key does not match its certificate")
	}
	return &CA{cert: cert, key: key}, nil
}

func (ca *CA) Fingerprint() string {
	digest := sha256.Sum256(ca.cert.Raw)
	return hex.EncodeToString(digest[:])
}

func NewNodeKey(nodeName string) (keyPEM, csrDER []byte, err error) {
	if nodeName == "" {
		return nil, nil, errors.New("node name is required")
	}
	key, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	csrDER, err = x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: nodeName},
	}, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create node CSR: %w", err)
	}
	keyPEM, err = encodeKey(key)
	if err != nil {
		return nil, nil, err
	}
	return keyPEM, csrDER, nil
}

// Sign uses the CSR solely as proof of possession; the issuer supplies the
// authenticated name and role rather than copying claims from the request.
func (ca *CA) Sign(csrDER []byte, nodeName, role string, ttl time.Duration) (certPEM []byte, err error) {
	if nodeName == "" || !validRole(role) || ttl <= 0 {
		return nil, errors.New("node name, cluster role, and positive certificate lifetime are required")
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, fmt.Errorf("parse node CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("verify node CSR: %w", err)
	}
	now := time.Now()
	notAfter := now.Add(ttl)
	if notAfter.After(ca.cert.NotAfter) {
		notAfter = ca.cert.NotAfter
	}
	if !notAfter.Truncate(time.Second).After(now) {
		return nil, errors.New("node certificate would be expired at issuance")
	}
	notBefore := now.Add(-clockSkew)
	if notBefore.Before(ca.cert.NotBefore) {
		notBefore = ca.cert.NotBefore
	}
	template := &x509.Certificate{
		SerialNumber: serialNumber(),
		Subject: pkix.Name{
			CommonName:         nodeName,
			OrganizationalUnit: []string{role},
		},
		URIs: []*url.URL{{
			Scheme:  "bhatti",
			Host:    "node",
			Path:    "/" + nodeName,
			RawPath: "/" + url.PathEscape(nodeName),
		}},
		NotBefore:             notBefore,
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, csr.PublicKey, ca.key)
	if err != nil {
		return nil, fmt.Errorf("sign node certificate: %w", err)
	}
	return certificatePEM(der), nil
}

func parseRoot(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("invalid cluster CA certificate PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse cluster CA certificate: %w", err)
	}
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, errors.New("cluster CA must use an ECDSA P-256 key")
	}
	if !cert.IsCA || !bytes.Equal(cert.RawSubject, cert.RawIssuer) {
		return nil, errors.New("cluster CA must be a self-issued CA certificate")
	}
	if err := cert.CheckSignatureFrom(cert); err != nil {
		return nil, fmt.Errorf("verify self-signed cluster CA: %w", err)
	}
	return cert, nil
}

func newKey() (*ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ECDSA key: %w", err)
	}
	return key, nil
}

func encodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("encode ECDSA key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), nil
}

func certificatePEM(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func serialNumber() *big.Int {
	var serial [16]byte
	rand.Read(serial[:])
	serial[0] |= 0x80
	return new(big.Int).SetBytes(serial[:])
}
