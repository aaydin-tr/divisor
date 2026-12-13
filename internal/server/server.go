// Package server runs the client-facing listener on whichever stack the
// config selects: fasthttp for HTTP/1.1, net/http's built-in HTTP/2 for HTTP/2.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
)

// Server is a running client-facing listener, stack-agnostic.
type Server interface {
	Shutdown(ctx context.Context) error
	ClientConnectionsCount() (count int32, measured bool)
}

// GetCertificateFunc hands every TLS handshake the certificate to serve
// (tls.Config.GetCertificate).
type GetCertificateFunc func(*tls.ClientHelloInfo) (*tls.Certificate, error)

// Start serves ln in the background, over TLS from getCertificate (nil with TLS off). The channel delivers
// the error that ended serving (a clean Shutdown delivers nothing); a nil error means a non-nil Server.
func Start(cfg *config.Config, balancer types.IBalancer, ln net.Listener, getCertificate GetCertificateFunc) (Server, <-chan error, error) {
	ln = withTCPKeepalive(ln, cfg.Server.TCPKeepalivePeriod)
	if cfg.Server.HttpVersion == config.Http2 {
		zap.S().Info("Starting net/http server with HTTP/2")
		return startNetHttp(cfg, balancer, ln, getCertificate)
	}
	zap.S().Info("Starting fasthttp server with HTTP/1.1")
	return startFasthttp(cfg, balancer, ln, getCertificate)
}

type fasthttpServer struct {
	*fasthttp.Server
	handedOver *proxy.HandedOverClientConnections
}

func (s fasthttpServer) Shutdown(ctx context.Context) error { return s.ShutdownWithContext(ctx) }
func (s fasthttpServer) ClientConnectionsCount() (count int32, measured bool) {
	return s.GetOpenConnectionsCount() + s.handedOver.Count(), true
}

func startFasthttp(cfg *config.Config, balancer types.IBalancer, ln net.Listener, getCertificate GetCertificateFunc) (Server, <-chan error, error) {
	handedOver := &proxy.HandedOverClientConnections{}
	srv := &fasthttp.Server{
		Handler:               proxy.NewFasthttpHandler(balancer, cfg.Server.WriteTimeout, !cfg.Server.DisableResponseBatching, handedOver),
		MaxIdleWorkerDuration: cfg.Server.MaxIdleWorkerDuration,
		Concurrency:           cfg.Server.Concurrency,
		ReadTimeout:           cfg.Server.ReadHeaderTimeout,
		HeaderReceived:        readBodyWithin(cfg.Server.ReadTimeout),
		WriteTimeout:          cfg.Server.WriteTimeout,
		IdleTimeout:           cfg.Server.IdleTimeout,
		DisableKeepalive:      cfg.Server.DisableKeepalive,
		MaxRequestBodySize:    cfg.Server.MaxRequestBodySize,
		ReadBufferSize:        cfg.Server.ReadBufferSize,
		WriteBufferSize:       cfg.Server.WriteBufferSize,
		MaxConnsPerIP:         cfg.Server.MaxConnsPerIP,
		MaxRequestsPerConn:    cfg.Server.MaxRequestsPerConn,
		TLSConfig:             tlsConfig(cfg, getCertificate),
		ErrorHandler:          proxy.ErrorHandler,
		ConnState:             handedOver.EndTheWebSocketOfAConnectionClosedBeforeTheTakeover,
		Name:                  "divisor",
		CloseOnShutdown:       true,
	}

	// fasthttp returns nil from Serve once Shutdown closes the listener.
	serve := func() error { return srv.Serve(ln) }
	if cfg.Server.ServesTLS() {
		serve = func() error { return srv.ServeTLS(ln, servedThroughGetCertificate, servedThroughGetCertificate) }
	}

	return fasthttpServer{srv, handedOver}, serveInBackground(cfg, serve), nil
}

// fasthttp reads a zero RequestConfig.ReadTimeout as "keep the header deadline", so an unlimited
// read_timeout needs a deadline that never comes.
const noRequestBodyReadDeadline = 100 * 365 * 24 * time.Hour

// fasthttp has one ReadTimeout, armed when a connection opens (after the TLS handshake) and at a keep-alive request's
// first byte: read_header_timeout takes it, and readBodyWithin moves the deadline to read_timeout for the body.
func readBodyWithin(readTimeout time.Duration) func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
	if readTimeout <= 0 {
		readTimeout = noRequestBodyReadDeadline
	}
	return func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
		return fasthttp.RequestConfig{ReadTimeout: readTimeout}
	}
}

type netHttpServer struct{ *http.Server }

func (s netHttpServer) Shutdown(ctx context.Context) error { return s.Server.Shutdown(ctx) }

// TODO: Implement net/http connection count (ConnState hook); net/http does
// not expose one. Until then the count is reported as not measured.
func (s netHttpServer) ClientConnectionsCount() (count int32, measured bool) { return 0, false }

func startNetHttp(cfg *config.Config, balancer types.IBalancer, ln net.Listener, getCertificate GetCertificateFunc) (Server, <-chan error, error) {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)

	srv := &http.Server{
		Addr:              cfg.GetAddr(),
		Handler:           proxy.NewNetHttpAdapter(balancer, cfg.Server.MaxRequestBodySize),
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		TLSConfig:         tlsConfig(cfg, getCertificate),
		Protocols:         &protocols,
		HTTP2:             &http.HTTP2Config{MaxConcurrentStreams: cfg.Server.HTTP2.MaxConcurrentStreams},
	}
	srv.SetKeepAlivesEnabled(!cfg.Server.DisableKeepalive)

	serve := func() error {
		err := srv.ServeTLS(ln, servedThroughGetCertificate, servedThroughGetCertificate)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
	return netHttpServer{srv}, serveInBackground(cfg, serve), nil
}

// Both stacks' ServeTLS load no file when given empty paths and a TLS config
// with GetCertificate (ADR 0012).
const servedThroughGetCertificate = ""

// tlsConfig is nil with TLS off. An unset tls_min_version stays zero, the runtime default.
func tlsConfig(cfg *config.Config, getCertificate GetCertificateFunc) *tls.Config {
	if !cfg.Server.ServesTLS() {
		return nil
	}
	return &tls.Config{MinVersion: cfg.Server.TLSMinVersionValue(), GetCertificate: getCertificate}
}

func serveInBackground(cfg *config.Config, serve func() error) <-chan error {
	errc := make(chan error, 1)
	go func() {
		zap.S().Infof("Divisor server is running on %s", cfg.GetURL())
		if err := serve(); err != nil {
			errc <- err
		}
	}()
	return errc
}
