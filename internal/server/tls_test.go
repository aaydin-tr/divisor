package server

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/internal/certificate"
	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// loadServedCertificate is main's first load of the config's pair.
func loadServedCertificate(t *testing.T, cfg *config.Config) *certificate.ServedCertificate {
	t.Helper()
	servedCertificate, err := certificate.LoadServedCertificate(cfg.Server.CertFile, cfg.Server.KeyFile)
	require.NoError(t, err)
	return servedCertificate
}

// getCertificateFor is what main hands Start: nil with TLS off.
func getCertificateFor(t *testing.T, cfg *config.Config) GetCertificateFunc {
	t.Helper()
	if !cfg.Server.ServesTLS() {
		return nil
	}
	return loadServedCertificate(t, cfg).GetCertificate
}

type tlsClientOfAListenerStack struct {
	name           string
	stack          listenerStack
	enableProtocol func(*http.Protocols)
}

var everyTLSClientOfAListenerStack = []tlsClientOfAListenerStack{
	{"fasthttp over TLS", fasthttpOverTLSStack, enableHTTP1},
	{"net/http, HTTP/1.1 client", netHttpStack, enableHTTP1},
	{"net/http, HTTP/2 client", netHttpStack, enableHTTP2},
}

// newTLSClient has its own Transport, so its first request is a full handshake, never a resumed session.
func (c tlsClientOfAListenerStack) newTLSClient(maxTLSVersion uint16) *http.Client {
	var protocols http.Protocols
	c.enableProtocol(&protocols)
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, MaxVersion: maxTLSVersion}, //nolint:gosec
		Protocols:       &protocols,
	}}
}

// servedCertificateDER is the leaf certificate the client's request was answered over.
func servedCertificateDER(t *testing.T, client *http.Client, url string) []byte {
	t.Helper()
	res, err := client.Get(url)
	require.NoError(t, err)
	defer res.Body.Close()
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	require.NotNil(t, res.TLS)
	return res.TLS.PeerCertificates[0].Raw
}

func TestANewHandshakeGetsTheReloadedCertificateWhileOpenConnectionsCarryOn(t *testing.T) {
	for _, client := range everyTLSClientOfAListenerStack {
		t.Run(client.name, func(t *testing.T) {
			cfg := client.stack.newConfig(t)
			require.Empty(t, cfg.Server.TLSMinVersion, "the TLS config must be built with tls_min_version unset too")
			servedCertificate := loadServedCertificate(t, cfg)
			ln := localListener(t)
			srv, _, err := Start(cfg, &mocks.MockBalancer{}, ln, servedCertificate.GetCertificate)
			require.NoError(t, err)
			defer srv.Shutdown(context.Background())
			url := client.stack.url(ln.Addr().String())

			clientConnectedBeforeTheReload := client.newTLSClient(tls.VersionTLS13)
			firstCertificate := servedCertificateDER(t, clientConnectedBeforeTheReload, url)

			_, err = testcert.WritePair(cfg.Server.CertFile, cfg.Server.KeyFile, time.Now().Add(90*24*time.Hour))
			require.NoError(t, err)
			require.NoError(t, servedCertificate.Reload(certificate.TriggerSIGHUP))

			renewedCertificate := servedCertificateDER(t, client.newTLSClient(tls.VersionTLS13), url)
			assert.NotEqual(t, firstCertificate, renewedCertificate, "a new handshake gets the reloaded certificate")
			assert.Equal(t, firstCertificate, servedCertificateDER(t, clientConnectedBeforeTheReload, url),
				"the connection opened before the reload carries on, on its own certificate")
		})
	}
}

func TestTLSMinVersionIsEnforcedOnEveryTLSListenerStack(t *testing.T) {
	for _, client := range everyTLSClientOfAListenerStack {
		t.Run(client.name, func(t *testing.T) {
			for _, tc := range []struct {
				name                string
				tlsMinVersion       string
				tls12ClientIsServed bool
			}{
				{"unset", "", true},
				{"1.3", config.TLSMinVersion13, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					cfg := client.stack.newConfig(t)
					cfg.Server.TLSMinVersion = tc.tlsMinVersion
					ln := localListener(t)
					srv, _, err := Start(cfg, &mocks.MockBalancer{}, ln, getCertificateFor(t, cfg))
					require.NoError(t, err)
					defer srv.Shutdown(context.Background())

					res, err := client.newTLSClient(tls.VersionTLS12).Get(client.stack.url(ln.Addr().String()))
					if !tc.tls12ClientIsServed {
						require.ErrorContains(t, err, "protocol version not supported")
						return
					}
					require.NoError(t, err)
					res.Body.Close()
					assert.Equal(t, uint16(tls.VersionTLS12), res.TLS.Version)
				})
			}
		})
	}
}
