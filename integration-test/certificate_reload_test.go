package integration

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"
	"time"
)

const certificateExpirySeries = "divisor_tls_certificate_expiry_timestamp_seconds"

// SIGHUP serves a renewed certificate without a restart: a new TLS connection is handed the renewed pair and
// proxied, and /metrics reports its expiry. The once-a-minute Certificate file check is the unit tests' to prove.
func TestCertificateReloadViaSIGHUP(t *testing.T) {
	t.Parallel()
	s := startScenario(t, ScenarioSpec{
		Name:             "certificate-reload",
		Type:             "round-robin",
		TLS:              true,
		ExposeMonitoring: true,
		Backends:         []BackendSpec{{ID: "a"}},
	})
	startedAt := divisorStartedAt(t, s)

	bootCertificate := parseCertificatePEM(t, s.Certs.CertPEM)
	assertFreshConnectionServed(t, s, "/before-certificate-reload", bootCertificate)
	assertCertificateExpiryOnMetrics(t, s, bootCertificate)

	renewedCertPEM, renewedKeyPEM := s.Certs.issueServerCertificate(t, time.Now().Add(48*time.Hour))
	renewedCertificate := parseCertificatePEM(t, renewedCertPEM)
	s.replaceCertificatePair(t, renewedCertPEM, renewedKeyPEM)
	s.ReloadDivisor(t)

	eventuallyLogged(t, s, `"msg":"Certificate reload applied"`, `"trigger":"SIGHUP"`)
	assertFreshConnectionServed(t, s, "/after-certificate-reload", renewedCertificate)
	assertCertificateExpiryOnMetrics(t, s, renewedCertificate)
	assertNotRestarted(t, s, startedAt)
}

// replaceCertificatePair overwrites the cert_file and key_file divisor booted on, inside the running container.
func (s *Scenario) replaceCertificatePair(t *testing.T, certPEM, keyPEM []byte) {
	t.Helper()
	s.runInDivisor(t, "replacing divisor's certificate pair",
		`printf '%s' "$1" > `+certPath+` && printf '%s' "$2" > `+keyPath, string(certPEM), string(keyPEM))
}

// assertFreshConnectionServed sends one request over a new TLS client, which has no session to resume, so the
// handshake hands over the certificate divisor serves now; the request must reach a Backend.
func assertFreshConnectionServed(t *testing.T, s *Scenario, path string, want *x509.Certificate) {
	t.Helper()
	client := s.NewClient(10 * time.Second)
	defer client.CloseIdleConnections()

	resp, err := client.Get(s.BaseURL + path)
	if err != nil {
		t.Fatalf("GET %s over a fresh TLS connection: %v", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Backend-Id") == "" {
		t.Fatalf("GET %s over a fresh TLS connection: status %d, want a Backend's 200", path, resp.StatusCode)
	}
	served := resp.TLS.PeerCertificates[0]
	if !bytes.Equal(served.Raw, want.Raw) {
		t.Fatalf("GET %s: divisor served the certificate with serial %s expiring %v, want serial %s expiring %v",
			path, served.SerialNumber, served.NotAfter, want.SerialNumber, want.NotAfter)
	}
}

func assertCertificateExpiryOnMetrics(t *testing.T, s *Scenario, want *x509.Certificate) {
	t.Helper()
	samples, err := scrapeMetrics(s)
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	if err := requireSample(samples, certificateExpirySeries, float64(want.NotAfter.Unix())); err != nil {
		t.Fatal(err)
	}
}

func parseCertificatePEM(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatalf("no PEM block in the certificate")
	}
	certificate, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parsing the certificate: %v", err)
	}
	return certificate
}
