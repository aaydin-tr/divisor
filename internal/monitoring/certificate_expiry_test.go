package monitoring

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const certificateExpirySeries = "divisor_tls_certificate_expiry_timestamp_seconds"

func TestCertificateExpiryIsTheServedCertificatesNotAfter(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, netHttpHTTP2Stack, newBackend(t, answerOK))

	assert.Equal(t, divisor.certificateFileExpiry(t), divisor.scrapeMetrics(t).valueOf(t, certificateExpirySeries))
}

func TestCertificateExpiryFollowsAnAppliedCertificateReload(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, netHttpHTTP2Stack, newBackend(t, answerOK))
	renewedExpiry := time.Date(2031, time.March, 4, 5, 6, 7, 0, time.UTC)
	_, err := testcert.WritePair(divisor.certFile, divisor.keyFile, renewedExpiry)
	require.NoError(t, err)

	require.NoError(t, divisor.servedCertificate.Reload(certificate.TriggerSIGHUP))

	assert.Equal(t, float64(renewedExpiry.Unix()), divisor.scrapeMetrics(t).valueOf(t, certificateExpirySeries))
}

func TestCertificateExpiryStaysTheRunningCertificatesAfterARejectedCertificateReload(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, netHttpHTTP2Stack, newBackend(t, answerOK))
	runningExpiry := divisor.certificateFileExpiry(t)
	require.NoError(t, os.WriteFile(divisor.certFile, []byte("not a certificate"), 0o600))

	require.Error(t, divisor.servedCertificate.Reload(certificate.TriggerSIGHUP))

	assert.Equal(t, runningExpiry, divisor.scrapeMetrics(t).valueOf(t, certificateExpirySeries))
}

func TestCertificateExpiryIsAbsentWithoutTLS(t *testing.T) {
	divisor := startScrapedDivisorInFrontOf(t, fasthttpStack, newBackend(t, answerOK))

	assert.False(t, divisor.scrapeMetrics(t).hasSeriesNamed(certificateExpirySeries))
}

// certificateFileExpiry is the NotAfter of the certificate in cert_file, in Unix seconds.
func (d *scrapedDivisor) certificateFileExpiry(t *testing.T) float64 {
	t.Helper()
	certPEM, err := os.ReadFile(d.certFile)
	require.NoError(t, err)
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	leaf, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return float64(leaf.NotAfter.Unix())
}
