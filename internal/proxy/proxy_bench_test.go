package proxy

import (
	"io"
	"net"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/aaydin-tr/divisor/pkg/logger"
	"github.com/valyala/fasthttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func BenchmarkRecordResponseTime(b *testing.B) {
	p := newTestProxy(&config.Backend{Url: "localhost:8080"}, nil, nil)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.recordResponseTime(time.Millisecond)
	}
}

func BenchmarkRecordResponseTimeParallel(b *testing.B) {
	p := newTestProxy(&config.Backend{Url: "localhost:8080"}, nil, nil)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p.recordResponseTime(time.Millisecond)
		}
	})
}

func BenchmarkRecentResponseTimeRead(b *testing.B) {
	p := newTestProxy(&config.Backend{Url: "localhost:8080"}, nil, nil)
	p.recordResponseTime(time.Millisecond)
	var sink float64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink = p.RecentResponseTime()
	}
	_ = sink
}

// Every iteration deletes X-Forwarded-For: the client request appends the Client IP to it, so a reused request
// would grow it on every iteration.
func BenchmarkServeClientRequest(b *testing.B) {
	handler := mockServer{}
	bServer := httptest.NewServer(&handler)
	defer bServer.Close()
	backend := config.Backend{Url: protocolRegex.ReplaceAllString(bServer.URL, "")}
	p := newTestProxy(&backend, nil, nil)

	ctx := fasthttp.RequestCtx{Request: *fasthttp.AcquireRequest(), Response: *fasthttp.AcquireResponse()}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx.Request.Header.DelBytes(XForwardedFor)
		p.serveClientRequest(&ctx) //nolint:errcheck
	}
}

func BenchmarkServeClientRequestRefusedDial(b *testing.B) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	refusedAddress := listener.Addr().String()
	_ = listener.Close()
	p := newTestProxy(&config.Backend{Url: refusedAddress, ProxyTimeout: time.Second}, nil, nil)

	ctx := fasthttp.RequestCtx{Request: *fasthttp.AcquireRequest(), Response: *fasthttp.AcquireResponse()}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx.Request.Header.DelBytes(XForwardedFor)
		p.serveClientRequest(&ctx) //nolint:errcheck
	}
}

func BenchmarkServeClientRequestParallel(b *testing.B) {
	handler := mockServer{}
	bServer := httptest.NewServer(&handler)
	defer bServer.Close()
	backend := config.Backend{Url: protocolRegex.ReplaceAllString(bServer.URL, "")}
	p := newTestProxy(&backend, nil, nil)

	b.RunParallel(func(pb *testing.PB) {
		ctx := fasthttp.RequestCtx{Request: *fasthttp.AcquireRequest(), Response: *fasthttp.AcquireResponse()}
		for pb.Next() {
			ctx.Request.Header.DelBytes(XForwardedFor)
			p.serveClientRequest(&ctx) //nolint:errcheck
		}
	})
}

// discardAccessLog enables the Access log against io.Discard, so the A/B
// benchmarks measure the emit cost (field building + JSON encoding) without
// terminal I/O.
func discardAccessLog(b *testing.B) {
	b.Helper()
	encoderConfig := zapcore.EncoderConfig{TimeKey: "time", EncodeTime: zapcore.ISO8601TimeEncoder}
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encoderConfig), zapcore.AddSync(io.Discard), zapcore.InfoLevel)
	b.Cleanup(logger.ReplaceAccessLogger(zap.New(core)))
}

func BenchmarkServeClientRequestAccessLog(b *testing.B) {
	handler := mockServer{}
	bServer := httptest.NewServer(&handler)
	defer bServer.Close()
	backend := config.Backend{Url: protocolRegex.ReplaceAllString(bServer.URL, "")}
	p := newTestProxy(&backend, nil, nil)
	discardAccessLog(b)

	ctx := fasthttp.RequestCtx{Request: *fasthttp.AcquireRequest(), Response: *fasthttp.AcquireResponse()}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx.Request.Header.DelBytes(XForwardedFor)
		p.serveClientRequest(&ctx) //nolint:errcheck
	}
}

func BenchmarkServeClientRequestAccessLogParallel(b *testing.B) {
	handler := mockServer{}
	bServer := httptest.NewServer(&handler)
	defer bServer.Close()
	backend := config.Backend{Url: protocolRegex.ReplaceAllString(bServer.URL, "")}
	p := newTestProxy(&backend, nil, nil)
	discardAccessLog(b)

	b.RunParallel(func(pb *testing.PB) {
		ctx := fasthttp.RequestCtx{Request: *fasthttp.AcquireRequest(), Response: *fasthttp.AcquireResponse()}
		for pb.Next() {
			ctx.Request.Header.DelBytes(XForwardedFor)
			p.serveClientRequest(&ctx) //nolint:errcheck
		}
	})
}

// The cost every request pays while the Access log is off.
func BenchmarkAccessLogDisabledCheck(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if logger.AccessLogEnabled() {
			b.Fatal("access log must be disabled in this benchmark")
		}
	}
}
