// Package certificate owns the TLS certificate divisor serves and its
// Certificate reload (ADR 0012).
package certificate

import (
	"bytes"
	"crypto/tls"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Trigger names what started a Certificate reload, for the log.
type Trigger string

const (
	TriggerSIGHUP               Trigger = "SIGHUP"
	TriggerCertificateFileCheck Trigger = "certificate file check"
)

// CertificateFileCheckInterval is how often divisor re-reads the pair by
// itself; fixed, not a config key (ADR 0012).
const CertificateFileCheckInterval = time.Minute

var ErrCertificateReloadClosed = errors.New("certificate reload refused, divisor is shutting down")

// ServedCertificate is the pair at server.cert_file / server.key_file that
// every TLS handshake gets.
type ServedCertificate struct {
	certFile, keyFile string
	served            atomic.Pointer[tls.Certificate]

	reloadMu     sync.Mutex
	lastPairRead pairRead
	// nil while the last pair read is the one served.
	lastPairReadRejection error
	closed                bool

	stopCertificateFileCheck chan struct{}
	certificateFileCheck     sync.WaitGroup
}

// LoadServedCertificate is the first load; divisor does not start when it fails.
func LoadServedCertificate(certFile, keyFile string) (*ServedCertificate, error) {
	s := &ServedCertificate{certFile: certFile, keyFile: keyFile, stopCertificateFileCheck: make(chan struct{})}
	s.lastPairRead = s.readPair()
	certificate, err := s.lastPairRead.load()
	if err != nil {
		return nil, err
	}
	s.served.Store(certificate)
	zap.S().Infow("Serving the TLS certificate", "not_after", s.NotAfter())
	s.warnIfTheServedCertificateExpired()
	return s, nil
}

// GetCertificate is the tls.Config.GetCertificate of both listener stacks.
func (s *ServedCertificate) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.served.Load(), nil
}

func (s *ServedCertificate) NotAfter() time.Time {
	return s.served.Load().Leaf.NotAfter
}

// Reload serves the pair the files hold when it changed and loads, else keeps the running one.
// It logs every call, a rejection or no change included (the Certificate file check does not).
func (s *ServedCertificate) Reload(trigger Trigger) error {
	return s.reloadUnlessClosed(func(outcome reloadOutcome) {
		if outcome.pairChanged || outcome.rejection != nil {
			s.logAppliedOrRejected(trigger, outcome)
			return
		}
		zap.S().Infow("Certificate reload found no change", "not_after", s.NotAfter())
	})
}

// checkCertificateFiles is the Certificate file check's step: Reload's, but it
// logs only a pair that changed, so a pair that stays broken is reported once.
func (s *ServedCertificate) checkCertificateFiles() {
	s.reloadUnlessClosed(func(outcome reloadOutcome) { //nolint:errcheck
		if outcome.pairChanged {
			s.logAppliedOrRejected(TriggerCertificateFileCheck, outcome)
		}
	})
}

func (s *ServedCertificate) reloadUnlessClosed(logOutcome func(reloadOutcome)) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	if s.closed {
		return ErrCertificateReloadClosed
	}
	outcome := s.loadPairIfChanged()
	logOutcome(outcome)
	return outcome.rejection
}

func (s *ServedCertificate) logAppliedOrRejected(trigger Trigger, outcome reloadOutcome) {
	if outcome.rejection != nil {
		zap.S().Errorw("Certificate reload rejected, divisor keeps serving the running certificate",
			"trigger", string(trigger), "error", outcome.rejection.Error(), "not_after", s.NotAfter())
		return
	}
	zap.S().Infow("Certificate reload applied", "trigger", string(trigger), "not_after", s.NotAfter())
	s.warnIfTheServedCertificateExpired()
}

// StartCertificateFileCheck runs the Certificate file check every interval
// until Close; main passes CertificateFileCheckInterval.
func (s *ServedCertificate) StartCertificateFileCheck(interval time.Duration) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	if s.closed {
		return
	}
	s.certificateFileCheck.Go(func() { s.checkCertificateFilesEvery(interval) })
}

func (s *ServedCertificate) checkCertificateFilesEvery(interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCertificateFileCheck:
			return
		case <-ticker.C:
			s.checkCertificateFiles()
		}
	}
}

// Close waits for a Certificate reload in flight, refuses every later one and stops the
// Certificate file check, so the served certificate stays put once shutdown begins.
func (s *ServedCertificate) Close() {
	s.reloadMu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stopCertificateFileCheck)
	}
	s.reloadMu.Unlock()
	s.certificateFileCheck.Wait()
}

func (s *ServedCertificate) warnIfTheServedCertificateExpired() {
	if notAfter := s.NotAfter(); time.Now().After(notAfter) {
		zap.S().Warnw("The served TLS certificate has expired", "not_after", notAfter)
	}
}

type reloadOutcome struct {
	// The files held other bytes, or another read error, than the last read.
	pairChanged bool
	rejection   error
}

func (s *ServedCertificate) loadPairIfChanged() reloadOutcome {
	read := s.readPair()
	if read.sameAs(s.lastPairRead) {
		return reloadOutcome{rejection: s.lastPairReadRejection}
	}
	certificate, err := read.load()
	s.lastPairRead, s.lastPairReadRejection = read, err
	if err != nil {
		return reloadOutcome{pairChanged: true, rejection: err}
	}
	s.served.Store(certificate)
	return reloadOutcome{pairChanged: true}
}

// pairRead is what one read of the two files found: their bytes, or the
// error that stopped the read.
type pairRead struct {
	certPEM, keyPEM []byte
	readErr         error
}

func (s *ServedCertificate) readPair() pairRead {
	certPEM, err := os.ReadFile(s.certFile)
	if err != nil {
		return pairRead{readErr: err}
	}
	keyPEM, err := os.ReadFile(s.keyFile)
	if err != nil {
		return pairRead{readErr: err}
	}
	return pairRead{certPEM: certPEM, keyPEM: keyPEM}
}

// A read error counts as the same read by its text, so it is reported once
// per cause, like a pair's bytes.
func (p pairRead) sameAs(other pairRead) bool {
	if p.readErr != nil || other.readErr != nil {
		return p.readErr != nil && other.readErr != nil && p.readErr.Error() == other.readErr.Error()
	}
	return bytes.Equal(p.certPEM, other.certPEM) && bytes.Equal(p.keyPEM, other.keyPEM)
}

// load is the one loader of the served certificate's first load and every Certificate reload (boot's
// config preparation checks the pair separately): the key must match, expiry is not judged.
func (p pairRead) load() (*tls.Certificate, error) {
	if p.readErr != nil {
		return nil, p.readErr
	}
	certificate, err := tls.X509KeyPair(p.certPEM, p.keyPEM)
	if err != nil {
		return nil, err
	}
	return &certificate, nil
}
