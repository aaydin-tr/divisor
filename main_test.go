package main

import (
	"bytes"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/reload"
	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

const (
	twoBackendsYAML   = "port: 8000\nbackends:\n  - url: a:8080\n  - url: b:8080\n"
	threeBackendsYAML = "port: 8000\nbackends:\n  - url: a:8080\n  - url: b:8080\n  - url: c:8080\n"
	restartOnlyYAML   = "port: 9000\nbackends:\n  - url: a:8080\n  - url: b:8080\n"
)

type recordingTarget struct{ appliedPlans []*config.ReloadPlan }

func (r *recordingTarget) ApplyReload(plan *config.ReloadPlan) types.AppliedReload {
	r.appliedPlans = append(r.appliedPlans, plan)
	return types.AppliedReload{}
}

// applyingTarget holds every Reload in ApplyReload until released, as a
// Reload Probing the Backends it adds does.
type applyingTarget struct {
	applying, released chan struct{}
	firstApply         sync.Once
}

func newApplyingTarget() *applyingTarget {
	return &applyingTarget{applying: make(chan struct{}), released: make(chan struct{})}
}

func (a *applyingTarget) ApplyReload(*config.ReloadPlan) types.AppliedReload {
	a.firstApply.Do(func() { close(a.applying) })
	<-a.released
	return types.AppliedReload{}
}

type recordingLookupLoop struct{ stopped bool }

func (r *recordingLookupLoop) StopLookupLoop() { r.stopped = true }

// sighupFixture is what SIGHUP acts on: a config file behind a Reloader and a
// pair of certificate files behind a ServedCertificate.
type sighupFixture struct {
	configPath, certFile, keyFile string
	runningConfig                 *config.Config
	reloadTarget                  *recordingTarget
	reloader                      *reload.Reloader
	servedCertificate             *certificate.ServedCertificate
}

func newSIGHUPFixture(t *testing.T) *sighupFixture {
	t.Helper()
	dir := t.TempDir()
	f := &sighupFixture{
		configPath:   filepath.Join(dir, "config.yaml"),
		certFile:     filepath.Join(dir, "cert.pem"),
		keyFile:      filepath.Join(dir, "key.pem"),
		reloadTarget: &recordingTarget{},
	}
	f.writeConfig(t, twoBackendsYAML)
	running, err := config.ParseConfigFile(f.configPath)
	require.NoError(t, err)
	require.NoError(t, running.PrepareConfig())
	f.runningConfig = running
	f.reloader = reload.NewReloader(f.configPath, running, f.reloadTarget)

	f.writeRenewedPair(t)
	f.servedCertificate, err = certificate.LoadServedCertificate(f.certFile, f.keyFile)
	require.NoError(t, err)
	return f
}

func generatePair(t *testing.T) (certPEM, keyPEM []byte) {
	t.Helper()
	certPEM, keyPEM, err := testcert.Generate(time.Now().Add(90 * 24 * time.Hour))
	require.NoError(t, err)
	return certPEM, keyPEM
}

func (f *sighupFixture) writeConfig(t *testing.T, configYAML string) {
	t.Helper()
	require.NoError(t, os.WriteFile(f.configPath, []byte(configYAML), 0o600))
}

func (f *sighupFixture) writeCertificate(t *testing.T, certPEM []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(f.certFile, certPEM, 0o600))
}

func (f *sighupFixture) writeRenewedPair(t *testing.T) (certPEM []byte) {
	t.Helper()
	certPEM, err := testcert.WritePair(f.certFile, f.keyFile, time.Now().Add(90*24*time.Hour))
	require.NoError(t, err)
	return certPEM
}

func (f *sighupFixture) assertServes(t *testing.T, certPEM []byte) {
	t.Helper()
	assert.True(t, f.serves(t, certPEM), "the served certificate is not the expected one")
}

func (f *sighupFixture) serves(t *testing.T, certPEM []byte) bool {
	t.Helper()
	served, err := f.servedCertificate.GetCertificate(&tls.ClientHelloInfo{})
	require.NoError(t, err)
	block, _ := pem.Decode(certPEM)
	require.NotNil(t, block)
	return bytes.Equal(block.Bytes, served.Certificate[0])
}

// sighupConsumers are main's SIGHUP consumers, each on its own channel as
// signal.Notify gives them; servedCertificate is nil with TLS off.
type sighupConsumers struct {
	channels []chan os.Signal
	stopped  sync.WaitGroup
}

func startSIGHUPConsumers(reloader *reload.Reloader, servedCertificate *certificate.ServedCertificate) *sighupConsumers {
	c := &sighupConsumers{}
	c.start(func(reloadRequested <-chan os.Signal) { reloadOnEverySignal(reloadRequested, reloader) })
	if servedCertificate != nil {
		c.start(func(reloadRequested <-chan os.Signal) {
			reloadCertificateOnEverySignal(reloadRequested, servedCertificate)
		})
	}
	return c
}

func (c *sighupConsumers) start(consumeSignals func(<-chan os.Signal)) {
	signals := make(chan os.Signal, 1)
	c.channels = append(c.channels, signals)
	c.stopped.Go(func() { consumeSignals(signals) })
}

// sendSIGHUP drops the signal for a consumer whose channel is full, as signal.Notify does.
func (c *sighupConsumers) sendSIGHUP() {
	for _, signals := range c.channels {
		select {
		case signals <- syscall.SIGHUP:
		default:
		}
	}
}

// stop returns once every consumer has handled the signals sent to it.
func (c *sighupConsumers) stop() {
	for _, signals := range c.channels {
		close(signals)
	}
	c.stopped.Wait()
}

func sendOneSIGHUP(reloader *reload.Reloader, servedCertificate *certificate.ServedCertificate) {
	consumers := startSIGHUPConsumers(reloader, servedCertificate)
	consumers.sendSIGHUP()
	consumers.stop()
}

func TestARejectedReloadStillLetsSIGHUPServeARenewedCertificate(t *testing.T) {
	f := newSIGHUPFixture(t)
	f.writeConfig(t, restartOnlyYAML)
	renewedCertPEM := f.writeRenewedPair(t)

	sendOneSIGHUP(f.reloader, f.servedCertificate)

	assert.Empty(t, f.reloadTarget.appliedPlans, "the Reload is rejected")
	f.assertServes(t, renewedCertPEM)
}

func TestARejectedCertificateReloadStillLetsSIGHUPApplyAReload(t *testing.T) {
	f := newSIGHUPFixture(t)
	f.writeConfig(t, threeBackendsYAML)
	runningCertPEM, err := os.ReadFile(f.certFile)
	require.NoError(t, err)
	halfWrittenCertPEM, _ := generatePair(t)
	f.writeCertificate(t, halfWrittenCertPEM)

	sendOneSIGHUP(f.reloader, f.servedCertificate)

	f.assertServes(t, runningCertPEM)
	require.Len(t, f.reloadTarget.appliedPlans, 1, "the Reload is applied")
	assert.Equal(t, []int{2}, f.reloadTarget.appliedPlans[0].AddedEntryNextPositions)
}

func TestWithTLSOffSIGHUPLogsNothingAboutCertificates(t *testing.T) {
	f := newSIGHUPFixture(t)
	core, logs := observer.New(zapcore.DebugLevel)
	t.Cleanup(zap.ReplaceGlobals(zap.New(core)))

	sendOneSIGHUP(f.reloader, nil)

	require.NotZero(t, logs.Len(), "the Reload logs its outcome")
	for _, entry := range logs.All() {
		assert.NotContains(t, strings.ToLower(entry.Message), "certificate")
	}
}

func TestStopReloadingRefusesACertificateReload(t *testing.T) {
	f := newSIGHUPFixture(t)

	stopReloading(nil, f.reloader, f.servedCertificate, &recordingLookupLoop{})

	assert.ErrorIs(t, f.servedCertificate.Reload(certificate.TriggerSIGHUP), certificate.ErrCertificateReloadClosed)
	assert.ErrorIs(t, f.reloader.Reload(reload.TriggerSIGHUP), reload.ErrReloaderClosed)
}

func TestStopReloadingStopsTheLookupLoop(t *testing.T) {
	f := newSIGHUPFixture(t)
	lookups := &recordingLookupLoop{}

	stopReloading(nil, f.reloader, f.servedCertificate, lookups)

	assert.True(t, lookups.stopped)
}

func TestStopReloadingRefusesACertificateReloadWhileAReloadIsStillApplying(t *testing.T) {
	f := newSIGHUPFixture(t)
	reloadTarget := newApplyingTarget()
	reloader := reload.NewReloader(f.configPath, f.runningConfig, reloadTarget)
	f.writeConfig(t, threeBackendsYAML)
	reloadApplied := make(chan error, 1)
	go func() { reloadApplied <- reloader.Reload(reload.TriggerSIGHUP) }()
	<-reloadTarget.applying

	reloadsStopped := make(chan struct{})
	go func() {
		stopReloading(nil, reloader, f.servedCertificate, &recordingLookupLoop{})
		close(reloadsStopped)
	}()

	assert.Eventually(t, func() bool {
		return errors.Is(f.servedCertificate.Reload(certificate.TriggerSIGHUP), certificate.ErrCertificateReloadClosed)
	}, 5*time.Second, time.Millisecond, "the Certificate reload is refused before the Reload in flight ends")
	close(reloadTarget.released)
	<-reloadsStopped
	require.NoError(t, <-reloadApplied)
}

func TestAReloadStillApplyingDoesNotHoldBackTheNextSIGHUPsCertificateReload(t *testing.T) {
	f := newSIGHUPFixture(t)
	reloadTarget := newApplyingTarget()
	reloader := reload.NewReloader(f.configPath, f.runningConfig, reloadTarget)
	f.writeConfig(t, threeBackendsYAML)
	consumers := startSIGHUPConsumers(reloader, f.servedCertificate)
	consumers.sendSIGHUP()
	<-reloadTarget.applying

	renewedCertPEM := f.writeRenewedPair(t)
	consumers.sendSIGHUP()

	assert.Eventually(t, func() bool { return f.serves(t, renewedCertPEM) }, 5*time.Second, time.Millisecond,
		"the second SIGHUP serves the renewed certificate while the first SIGHUP's Reload still applies")
	close(reloadTarget.released)
	consumers.stop()
}
