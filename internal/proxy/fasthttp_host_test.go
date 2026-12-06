package proxy

import (
	"bufio"
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// The fasthttp behavior divisor's Host handling rests on (ADR 0013); recheck on every fasthttp bump.

func readServerRequest(t *testing.T, rawRequest string) *fasthttp.Request {
	t.Helper()
	var req fasthttp.Request
	require.NoError(t, req.Read(bufio.NewReader(strings.NewReader(rawRequest))))
	return &req
}

func wireHost(t *testing.T, req *fasthttp.Request) string {
	t.Helper()
	var wire bytes.Buffer
	writer := bufio.NewWriter(&wire)
	require.NoError(t, req.Write(writer))
	require.NoError(t, writer.Flush())
	written, err := http.ReadRequest(bufio.NewReader(&wire))
	require.NoError(t, err)
	return written.Host
}

func TestFasthttpRequestHostIsTheURIsAndHeaderHostIsTheHeaders(t *testing.T) {
	req := readServerRequest(t, "GET /path HTTP/1.1\r\nHost: App.Example:8443\r\n\r\n")

	assert.Equal(t, "App.Example:8443", string(req.Header.Host()))
	assert.Equal(t, "app.example:8443", string(req.Host()), "the URI's host is lowercased")
	assert.Equal(t, "app.example:8443", string(req.URI().Host()))

	req.SetHost("other.example")
	assert.Equal(t, "other.example", string(req.URI().Host()))
	assert.Equal(t, "App.Example:8443", string(req.Header.Host()), "Request.SetHost changes the URI's host only")

	req.Header.SetHost("third.example")
	assert.Equal(t, "other.example", string(req.Host()), "Header.SetHost changes the header only")
}

func TestFasthttpWritesTheURIsHostUnlessUseHostHeader(t *testing.T) {
	t.Run("without UseHostHeader, Request.SetHost reaches the wire and Header.SetHost does not", func(t *testing.T) {
		req := readServerRequest(t, "GET / HTTP/1.1\r\nHost: app.example\r\n\r\n")
		req.SetHost("uri.example")
		req.Header.SetHost("header.example")
		assert.Equal(t, "uri.example", wireHost(t, req))
	})

	t.Run("with UseHostHeader, Header.SetHost reaches the wire and Request.SetHost does not", func(t *testing.T) {
		req := readServerRequest(t, "GET / HTTP/1.1\r\nHost: app.example\r\n\r\n")
		req.UseHostHeader = true
		req.SetHost("uri.example")
		assert.Equal(t, "app.example", wireHost(t, req))

		req.Header.SetHost("header.example")
		assert.Equal(t, "header.example", wireHost(t, req))
	})

	t.Run("with UseHostHeader and no Host header, the URI's host is written", func(t *testing.T) {
		req := readServerRequest(t, "GET / HTTP/1.0\r\n\r\n")
		req.UseHostHeader = true
		req.SetHost("backend:8080")
		assert.Equal(t, "backend:8080", wireHost(t, req))
	})
}

func TestFasthttpServerTakesAnAbsoluteFormTargetsAuthorityAsTheHostHeader(t *testing.T) {
	listener := fasthttputil.NewInmemoryListener()
	hostHeaders := make(chan string, 1)
	server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
		hostHeaders <- string(ctx.Request.Header.Host()) + " " + string(ctx.Request.Host())
	}}
	go server.Serve(listener) //nolint:errcheck
	t.Cleanup(func() { _ = server.Shutdown() })

	conn, err := listener.Dial()
	require.NoError(t, err)
	defer conn.Close()
	_, err = conn.Write([]byte("GET http://Target.Example:8080/path HTTP/1.1\r\nHost: header.example\r\n\r\n"))
	require.NoError(t, err)

	assert.Equal(t, "Target.Example:8080 target.example:8080", <-hostHeaders, "the Host header, then the URI's host")
}
