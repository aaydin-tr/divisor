package logger

import (
	"os"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// The Access log is a machine stream: always JSON on stdout, regardless of
// logging.format (.scratch/logging/spec.md). A nil pointer is the zero state
// before any Init and means off; loadAccessLogger normalizes it.
var accessLogger atomic.Pointer[zap.Logger]

var noopAccessLogger = zap.NewNop()

func loadAccessLogger() *zap.Logger {
	if logger := accessLogger.Load(); logger != nil {
		return logger
	}
	return noopAccessLogger
}

const accessLogTimeLayout = "2006-01-02T15:04:05.000Z07:00"

// short_circuit and bytes_in never share a line: a Middleware's own response is never a WebSocket.
const fieldCountOfALineWithEveryOptionalField = 12

// One slot fewer than such a line needs, so only it grows its fields: a twelfth slot puts every line's fields in the
// next allocation size class, 128 bytes more.
const accessLogFieldCapacity = fieldCountOfALineWithEveryOptionalField - 1

// AccessLogEntry is one answered request. An empty Backend (the zero-Alive 503) omits backend and request_seq;
// Backend is the last Attempt's, FailedBackends the earlier Attempts' in order, BackendEntry the Resolved entry Backend
// came from, TrustedProxy the TCP peer's address when it is a Trusted proxy: each omitted when empty.
type AccessLogEntry struct {
	ClientIP        string
	TrustedProxy    string
	Method          string
	Path            string
	Status          int
	Backend         string
	BackendEntry    string
	FailedBackends  []string
	Duration        time.Duration
	BytesOut        int
	RequestSequence uint64
	ShortCircuit    bool
}

// InitAccessLogger installs the Access log's stdout core, or a no-op core
// when the config leaves it off, so the request path pays only
// AccessLogEnabled's check.
func InitAccessLogger(enabled bool) {
	if !enabled {
		accessLogger.Store(noopAccessLogger)
		return
	}

	encoderConfig := zapcore.EncoderConfig{
		TimeKey:    "time",
		LevelKey:   zapcore.OmitKey,
		NameKey:    zapcore.OmitKey,
		CallerKey:  zapcore.OmitKey,
		MessageKey: zapcore.OmitKey,
		LineEnding: zapcore.DefaultLineEnding,
		EncodeTime: func(t time.Time, encoder zapcore.PrimitiveArrayEncoder) {
			encoder.AppendString(t.UTC().Format(accessLogTimeLayout))
		},
	}
	core := zapcore.NewCore(zapcore.NewJSONEncoder(encoderConfig), zapcore.Lock(os.Stdout), zapcore.InfoLevel)
	accessLogger.Store(zap.New(core))
}

// ReplaceAccessLogger swaps in a caller-built logger (tests observe the
// Access log through zap cores) and returns a restore func.
func ReplaceAccessLogger(logger *zap.Logger) func() {
	previous := accessLogger.Swap(logger)
	return func() { accessLogger.Store(previous) }
}

func AccessLogEnabled() bool {
	return loadAccessLogger().Core().Enabled(zapcore.InfoLevel)
}

func LogAccess(entry *AccessLogEntry) {
	loadAccessLogger().Info("", accessLogFields(entry)...)
}

// LogWebSocketAccess writes a WebSocket's line, written when it ends: entry's fields, then bytes_in, the bytes it wrote
// to its Backend after the handshake. Only this line has bytes_in.
func LogWebSocketAccess(entry *AccessLogEntry, bytesIn int64) {
	loadAccessLogger().Info("", append(accessLogFields(entry), zap.Int64("bytes_in", bytesIn))...)
}

func accessLogFields(entry *AccessLogEntry) []zap.Field {
	fields := make([]zap.Field, 0, accessLogFieldCapacity)
	fields = append(fields, zap.String("client_ip", entry.ClientIP))
	if entry.TrustedProxy != "" {
		fields = append(fields, zap.String("trusted_proxy", entry.TrustedProxy))
	}
	fields = append(fields,
		zap.String("method", entry.Method),
		zap.String("path", entry.Path),
		zap.Int("status", entry.Status),
	)
	if entry.Backend != "" {
		fields = append(fields,
			zap.String("backend", entry.Backend),
			zap.Uint64("request_seq", entry.RequestSequence),
		)
	}
	if entry.BackendEntry != "" {
		fields = append(fields, zap.String("backend_entry", entry.BackendEntry))
	}
	if len(entry.FailedBackends) > 0 {
		fields = append(fields, zap.Strings("failed_backends", entry.FailedBackends))
	}
	fields = append(fields,
		zap.Float64("duration_ms", float64(entry.Duration)/float64(time.Millisecond)),
		zap.Int("bytes_out", entry.BytesOut),
	)
	if entry.ShortCircuit {
		fields = append(fields, zap.Bool("short_circuit", true))
	}
	return fields
}
