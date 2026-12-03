package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/sahil-shubham/bhatti/pkg"
)

// certCheckInterval bounds how often a certificate's files are stat'ed for a
// renewal: at most once per interval, on a handshake.
const certCheckInterval = 30 * time.Second

// certFile is a certificate and key on disk, re-read when either file changes
// so a renewal (lego, certbot) takes effect without restarting the daemon. A
// reload that fails, such as a renewal caught between writing the certificate
// and its key, keeps serving the certificate already loaded and is retried at
// the next check.
type certFile struct {
	certPath, keyPath string

	mu      sync.Mutex
	cert    *tls.Certificate
	stamp   [2]time.Time // modification times of the files cert was read from
	checked time.Time
}

func loadCertFile(certPath, keyPath string) (*certFile, error) {
	c := &certFile{certPath: certPath, keyPath: keyPath}
	if err := c.load(time.Now()); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *certFile) mtimes() ([2]time.Time, error) {
	var stamp [2]time.Time
	for i, p := range []string{c.certPath, c.keyPath} {
		fi, err := os.Stat(p)
		if err != nil {
			return stamp, err
		}
		stamp[i] = fi.ModTime()
	}
	return stamp, nil
}

func (c *certFile) load(now time.Time) error {
	stamp, err := c.mtimes()
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(c.certPath, c.keyPath)
	if err != nil {
		return err
	}
	c.cert, c.stamp, c.checked = &cert, stamp, now
	return nil
}

// get returns the certificate to serve, first re-reading the files if they
// changed since the last check.
func (c *certFile) get(now time.Time) *tls.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.checked) < certCheckInterval {
		return c.cert
	}
	c.checked = now
	stamp, err := c.mtimes()
	if err != nil {
		slog.Warn("TLS certificate unreadable, keeping the loaded one", "cert", c.certPath, "error", err)
		return c.cert
	}
	if stamp == c.stamp {
		return c.cert
	}
	if err := c.load(now); err != nil {
		slog.Warn("TLS certificate reload failed, keeping the loaded one", "cert", c.certPath, "error", err)
		return c.cert
	}
	notAfter := ""
	if leaf, err := x509.ParseCertificate(c.cert.Certificate[0]); err == nil {
		notAfter = leaf.NotAfter.UTC().Format(time.RFC3339)
	}
	slog.Info("TLS certificate reloaded", "cert", c.certPath, "not_after", notAfter)
	return c.cert
}

// domainTLS chooses each handshake's certificate by server name among the
// configured domains: an API host or a name under a proxy zone (the longest
// zone wins). A domain with tls_cert serves that file; one with only
// acme_email gets per-name certificates from one autocert manager.
type domainTLS struct {
	domains []pkg.DomainConfig
	certs   []*certFile // per domain; nil for an ACME domain
	acme    *autocert.Manager
}

func newDomainTLS(domains []pkg.DomainConfig, dataDir string, hostPolicy autocert.HostPolicy) (*domainTLS, error) {
	d := &domainTLS{domains: domains, certs: make([]*certFile, len(domains))}
	for i, dom := range domains {
		if dom.TLSCert != "" {
			c, err := loadCertFile(dom.TLSCert, dom.TLSKey)
			if err != nil {
				return nil, fmt.Errorf("%s: load TLS cert: %w", dom.APIHost, err)
			}
			d.certs[i] = c
			continue
		}
		if d.acme == nil {
			slog.Warn("per-alias TLS is rate-limited to 50 new aliases/week — for preview environments, use a wildcard cert (tls_cert/tls_key)", "api_host", dom.APIHost)
			certDir := filepath.Join(dataDir, "certs")
			if err := os.MkdirAll(certDir, 0o700); err != nil {
				return nil, err
			}
			d.acme = &autocert.Manager{
				Prompt:     autocert.AcceptTOS,
				HostPolicy: hostPolicy,
				Cache:      autocert.DirCache(certDir),
				Email:      dom.ACMEEmail,
			}
		}
	}
	return d, nil
}

// index is the domain serving name, or -1.
func (d *domainTLS) index(name string) int {
	best, zone := -1, 0
	for i, dom := range d.domains {
		if dom.APIHost == name {
			return i
		}
		if len(dom.ProxyZone) > zone && strings.HasSuffix(name, "."+dom.ProxyZone) {
			best, zone = i, len(dom.ProxyZone)
		}
	}
	return best
}

func (d *domainTLS) GetCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	i := d.index(strings.ToLower(strings.TrimSuffix(hello.ServerName, ".")))
	if i < 0 {
		// No SNI, or a name outside every domain: the first domain's
		// certificate, as a single-certificate server answers.
		i = 0
	}
	if c := d.certs[i]; c != nil {
		return c.get(time.Now()), nil
	}
	return d.acme.GetCertificate(hello)
}

// config is the :443 TLS config. HTTP/2 is not offered (see startDomainMode);
// ACME's TLS-ALPN challenge protocol is, when a domain uses ACME.
func (d *domainTLS) config() *tls.Config {
	protos := []string{"http/1.1"}
	if d.acme != nil {
		protos = append(protos, acme.ALPNProto)
	}
	return &tls.Config{GetCertificate: d.GetCertificate, NextProtos: protos}
}

// httpHandler is the :80 handler: ACME HTTP challenges when a domain uses
// ACME, otherwise a redirect to HTTPS.
func (d *domainTLS) httpHandler() http.Handler {
	if d.acme != nil {
		return d.acme.HTTPHandler(http.HandlerFunc(redirectHTTPS))
	}
	return http.HandlerFunc(redirectHTTPS)
}
