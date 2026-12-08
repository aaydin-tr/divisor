package certificate

import (
	"crypto/tls"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	loadedMessage   = "Serving the TLS certificate"
	appliedMessage  = "Certificate reload applied"
	rejectedMessage = "Certificate reload rejected, divisor keeps serving the running certificate"
	noChangeMessage = "Certificate reload found no change"
)

type pemPair struct {
	certPEM, keyPEM []byte
	notAfter        time.Time
}

func generatePair(t *testing.T, notAfter time.Time) pemPair {
	t.Helper()
	notAfter = notAfter.UTC().Truncate(time.Second)
	certPEM, keyPEM, err := testcert.Generate(notAfter)
	require.NoError(t, err)
	return pemPair{certPEM: certPEM, keyPEM: keyPEM, notAfter: notAfter}
}

func generateValidPair(t *testing.T, validFor time.Duration) pemPair {
	t.Helper()
	return generatePair(t, time.Now().Add(validFor))
}

type pairPaths struct{ certFile, keyFile string }

func newPairPaths(t *testing.T) pairPaths {
	t.Helper()
	dir := t.TempDir()
	return pairPaths{certFile: filepath.Join(dir, "cert.pem"), keyFile: filepath.Join(dir, "key.pem")}
}

func (p pairPaths) writeCertificate(t *testing.T, pair pemPair) {
	t.Helper()
	require.NoError(t, os.WriteFile(p.certFile, pair.certPEM, 0o600))
}

func (p pairPaths) writeKey(t *testing.T, pair pemPair) {
	t.Helper()
	require.NoError(t, os.WriteFile(p.keyFile, pair.keyPEM, 0o600))
}

func (p pairPaths) write(t *testing.T, pair pemPair) {
	t.Helper()
	p.writeCertificate(t, pair)
	p.writeKey(t, pair)
}

func observeLogs(t *testing.T) *observer.ObservedLogs {
	t.Helper()
	core, observed := observer.New(zapcore.InfoLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))
	return observed
}

func loadServedCertificate(t *testing.T, paths pairPaths, pair pemPair) *ServedCertificate {
	t.Helper()
	paths.write(t, pair)
	served, err := LoadServedCertificate(paths.certFile, paths.keyFile)
	require.NoError(t, err)
	return served
}

func assertServes(t *testing.T, served *ServedCertificate, pair pemPair) {
	t.Helper()
	certificate, err := served.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	block, _ := pem.Decode(pair.certPEM)
	require.NotNil(t, block)
	assert.Equal(t, block.Bytes, certificate.Certificate[0], "GetCertificate hands out the expected pair")
	assert.Equal(t, pair.notAfter, served.NotAfter().UTC())
}

func TestLoadServesThePairAndLogsItsExpiry(t *testing.T) {
	logs := observeLogs(t)
	pair := generateValidPair(t, 90*24*time.Hour)

	served := loadServedCertificate(t, newPairPaths(t), pair)

	assertServes(t, served, pair)
	startup := logs.FilterMessage(loadedMessage).All()
	require.Len(t, startup, 1)
	assert.Equal(t, zapcore.InfoLevel, startup[0].Level)
	assertNotAfter(t, pair, startup[0])
	assert.Equal(t, 1, logs.Len(), "startup logs the expiry once")
}

func assertNotAfter(t *testing.T, pair pemPair, entry observer.LoggedEntry) {
	t.Helper()
	notAfter, ok := entry.ContextMap()["not_after"].(time.Time)
	require.True(t, ok, "not_after is logged as a time")
	assert.True(t, pair.notAfter.Equal(notAfter), "not_after %v, want %v", notAfter, pair.notAfter)
}

func TestLoadRefusesAPairThatDoesNotLoad(t *testing.T) {
	tests := []struct {
		name      string
		writePair func(t *testing.T, paths pairPaths)
	}{
		{"mismatched", func(t *testing.T, paths pairPaths) {
			paths.writeCertificate(t, generateValidPair(t, time.Hour))
			paths.writeKey(t, generateValidPair(t, time.Hour))
		}},
		{"missing certificate", func(t *testing.T, paths pairPaths) { paths.writeKey(t, generateValidPair(t, time.Hour)) }},
		{"missing key", func(t *testing.T, paths pairPaths) { paths.writeCertificate(t, generateValidPair(t, time.Hour)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := newPairPaths(t)
			tt.writePair(t, paths)

			served, err := LoadServedCertificate(paths.certFile, paths.keyFile)

			assert.Error(t, err)
			assert.Nil(t, served)
		})
	}
}

func TestReloadServesARenewedPair(t *testing.T) {
	paths := newPairPaths(t)
	served := loadServedCertificate(t, paths, generateValidPair(t, 30*24*time.Hour))
	logs := observeLogs(t)
	renewed := generateValidPair(t, 90*24*time.Hour)

	paths.write(t, renewed)
	require.NoError(t, served.Reload(TriggerSIGHUP))

	assertServes(t, served, renewed)
	applied := logs.FilterMessage(appliedMessage).All()
	require.Len(t, applied, 1)
	assert.Equal(t, zapcore.InfoLevel, applied[0].Level)
	assert.Equal(t, "SIGHUP", applied[0].ContextMap()["trigger"])
	assertNotAfter(t, renewed, applied[0])
	assert.Equal(t, 1, logs.Len(), "a pair still valid logs no warning")
}

func TestReloadKeepsTheRunningCertificateWhenThePairDoesNotLoad(t *testing.T) {
	tests := []struct {
		name        string
		replacePair func(t *testing.T, paths pairPaths)
	}{
		{"half-written: new certificate, old key", func(t *testing.T, paths pairPaths) {
			paths.writeCertificate(t, generateValidPair(t, 90*24*time.Hour))
		}},
		{"missing certificate", func(t *testing.T, paths pairPaths) { require.NoError(t, os.Remove(paths.certFile)) }},
		{"missing key", func(t *testing.T, paths pairPaths) { require.NoError(t, os.Remove(paths.keyFile)) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			paths := newPairPaths(t)
			running := generateValidPair(t, 30*24*time.Hour)
			served := loadServedCertificate(t, paths, running)
			logs := observeLogs(t)

			tt.replacePair(t, paths)

			assert.Error(t, served.Reload(TriggerSIGHUP))
			assertServes(t, served, running)
			rejected := logs.FilterMessage(rejectedMessage).All()
			require.Len(t, rejected, 1)
			assert.Equal(t, zapcore.ErrorLevel, rejected[0].Level)
			assert.Equal(t, "SIGHUP", rejected[0].ContextMap()["trigger"])
			assert.NotEmpty(t, rejected[0].ContextMap()["error"])
			assertNotAfter(t, running, rejected[0])
			assert.Equal(t, 1, logs.Len())
		})
	}
}

func TestReloadLogsABrokenPairOnEverySIGHUPAndServesItOnceCompleted(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)
	renewed := generateValidPair(t, 90*24*time.Hour)

	paths.writeCertificate(t, renewed)
	assert.Error(t, served.Reload(TriggerSIGHUP))
	assert.Error(t, served.Reload(TriggerSIGHUP), "the same broken bytes are still rejected")
	assert.Equal(t, 2, logs.FilterMessage(rejectedMessage).Len(), "SIGHUP answers every time")
	assertServes(t, served, running)

	paths.writeKey(t, renewed)
	require.NoError(t, served.Reload(TriggerSIGHUP))
	assertServes(t, served, renewed)
	assert.Equal(t, 1, logs.FilterMessage(appliedMessage).Len())
}

func TestReloadOfUnchangedFilesFindsNoChange(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)

	paths.write(t, running)
	require.NoError(t, served.Reload(TriggerSIGHUP))

	assertServes(t, served, running)
	noChange := logs.FilterMessage(noChangeMessage).All()
	require.Len(t, noChange, 1)
	assert.Equal(t, zapcore.InfoLevel, noChange[0].Level)
	assertNotAfter(t, running, noChange[0])
	assert.Equal(t, 1, logs.Len())
}

func TestReloadServesAnExpiredPairWithAWarning(t *testing.T) {
	paths := newPairPaths(t)
	served := loadServedCertificate(t, paths, generateValidPair(t, 30*24*time.Hour))
	logs := observeLogs(t)
	expired := generatePair(t, time.Now().Add(-time.Hour))

	paths.write(t, expired)
	require.NoError(t, served.Reload(TriggerSIGHUP))

	assertServes(t, served, expired)
	assert.Equal(t, 1, logs.FilterMessage(appliedMessage).Len())
	warnings := logs.FilterLevelExact(zapcore.WarnLevel).All()
	require.Len(t, warnings, 1)
	assertNotAfter(t, expired, warnings[0])
}

func TestLoadServesAnExpiredPairWithAWarning(t *testing.T) {
	logs := observeLogs(t)
	expired := generatePair(t, time.Now().Add(-time.Hour))

	served := loadServedCertificate(t, newPairPaths(t), expired)

	assertServes(t, served, expired)
	assert.Equal(t, 1, logs.FilterLevelExact(zapcore.WarnLevel).Len())
}

func TestReloadAfterCloseIsRefused(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)
	paths.write(t, generateValidPair(t, 90*24*time.Hour))

	served.Close()

	assert.ErrorIs(t, served.Reload(TriggerSIGHUP), ErrCertificateReloadClosed)
	assertServes(t, served, running)
	assert.Equal(t, 0, logs.Len(), "a refused Certificate reload logs nothing")
}

func TestCertificateFileCheckServesAReplacedPair(t *testing.T) {
	paths := newPairPaths(t)
	served := loadServedCertificate(t, paths, generateValidPair(t, 30*24*time.Hour))
	logs := observeLogs(t)
	renewed := generateValidPair(t, 90*24*time.Hour)

	paths.write(t, renewed)
	served.checkCertificateFiles()

	assertServes(t, served, renewed)
	applied := logs.FilterMessage(appliedMessage).All()
	require.Len(t, applied, 1)
	assert.Equal(t, "certificate file check", applied[0].ContextMap()["trigger"])
	assertNotAfter(t, renewed, applied[0])
	assert.Equal(t, 1, logs.Len())
}

func TestCertificateFileCheckOfUnchangedFilesLogsNothing(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)

	paths.write(t, running)
	served.checkCertificateFiles()
	served.checkCertificateFiles()

	assertServes(t, served, running)
	assert.Equal(t, 0, logs.Len())
}

func TestCertificateFileCheckServesAHalfWrittenPairOnceItIsCompleted(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)
	renewed := generateValidPair(t, 90*24*time.Hour)

	paths.writeCertificate(t, renewed)
	served.checkCertificateFiles()
	assertServes(t, served, running)
	rejected := logs.FilterMessage(rejectedMessage).All()
	require.Len(t, rejected, 1)
	assert.Equal(t, zapcore.ErrorLevel, rejected[0].Level)
	assert.Equal(t, "certificate file check", rejected[0].ContextMap()["trigger"])
	assertNotAfter(t, running, rejected[0])

	paths.writeKey(t, renewed)
	served.checkCertificateFiles()
	assertServes(t, served, renewed)
	assert.Equal(t, 1, logs.FilterMessage(appliedMessage).Len())
}

func TestCertificateFileCheckLogsABrokenPairOncePerFileContent(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)

	paths.writeCertificate(t, generateValidPair(t, 90*24*time.Hour))
	served.checkCertificateFiles()
	served.checkCertificateFiles()
	served.checkCertificateFiles()
	assert.Equal(t, 1, logs.FilterMessage(rejectedMessage).Len(), "the same broken bytes are logged once")

	paths.writeCertificate(t, generateValidPair(t, 60*24*time.Hour))
	served.checkCertificateFiles()
	served.checkCertificateFiles()
	assert.Equal(t, 2, logs.FilterMessage(rejectedMessage).Len(), "other broken bytes are logged again")

	assert.Error(t, served.Reload(TriggerSIGHUP))
	served.checkCertificateFiles()
	rejected := logs.FilterMessage(rejectedMessage).All()
	require.Len(t, rejected, 3, "SIGHUP answers, the check stays quiet")
	assert.Equal(t, "SIGHUP", rejected[2].ContextMap()["trigger"])
	assertServes(t, served, running)
	assert.Equal(t, 3, logs.Len())
}

func TestCertificateFileCheckLogsAMissingFileOnce(t *testing.T) {
	paths := newPairPaths(t)
	running := generateValidPair(t, 30*24*time.Hour)
	served := loadServedCertificate(t, paths, running)
	logs := observeLogs(t)

	require.NoError(t, os.Remove(paths.keyFile))
	served.checkCertificateFiles()
	served.checkCertificateFiles()
	served.checkCertificateFiles()

	assertServes(t, served, running)
	rejected := logs.FilterMessage(rejectedMessage).All()
	require.Len(t, rejected, 1)
	assert.NotEmpty(t, rejected[0].ContextMap()["error"])
	assert.Equal(t, 1, logs.Len())
}

const certificateFileCheckIntervalForTests = 20 * time.Millisecond

func TestCertificateFileCheckServesARenewedPairWithNoSignal(t *testing.T) {
	paths := newPairPaths(t)
	served := loadServedCertificate(t, paths, generateValidPair(t, 30*24*time.Hour))
	t.Cleanup(served.Close)
	logs := observeLogs(t)
	renewed := generateValidPair(t, 90*24*time.Hour)

	served.StartCertificateFileCheck(certificateFileCheckIntervalForTests)
	paths.write(t, renewed)

	require.Eventually(t, func() bool { return logs.FilterMessage(appliedMessage).Len() == 1 }, 5*time.Second, 10*time.Millisecond)
	assertServes(t, served, renewed)
}

// synctest.Test fails when the check's goroutine outlives Close.
func TestCloseStopsTheCertificateFileCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		paths := newPairPaths(t)
		running := generateValidPair(t, 30*24*time.Hour)
		served := loadServedCertificate(t, paths, running)
		logs := observeLogs(t)
		served.StartCertificateFileCheck(CertificateFileCheckInterval)

		served.Close()
		paths.write(t, generateValidPair(t, 90*24*time.Hour))
		time.Sleep(3 * CertificateFileCheckInterval)

		assertServes(t, served, running)
		assert.Equal(t, 0, logs.Len(), "no check runs once closed")
	})
}
