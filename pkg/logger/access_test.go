package logger

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// disableAccessLoggerOnCleanup pins the package-global access logger back to disabled
// when the test ends, so tests cannot leak state into each other.
func disableAccessLoggerOnCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { InitAccessLogger(false) })
}

func fullAccessLogEntry() *AccessLogEntry {
	return &AccessLogEntry{
		ClientIP:        "10.0.0.1",
		Method:          "GET",
		Path:            "/api/users",
		Status:          200,
		Backend:         "backend-1:8080",
		Duration:        1500 * time.Microsecond,
		BytesOut:        512,
		RequestSequence: 42,
	}
}

func TestAccessLogWritesOneJSONLineToStdout(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	stderr, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		LogAccess(fullAccessLogEntry())
	})

	assert.Empty(t, stderr)
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	require.Len(t, lines, 1)

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(lines[0]), &entry), "access log line is not JSON: %q", lines[0])
	assert.Equal(t, "10.0.0.1", entry["client_ip"])
	assert.Equal(t, "GET", entry["method"])
	assert.Equal(t, "/api/users", entry["path"])
	assert.Equal(t, float64(200), entry["status"])
	assert.Equal(t, "backend-1:8080", entry["backend"])
	assert.Equal(t, 1.5, entry["duration_ms"])
	assert.Equal(t, float64(512), entry["bytes_out"])
	assert.Equal(t, float64(42), entry["request_seq"])
	assert.NotContains(t, entry, "short_circuit")
	assert.NotContains(t, entry, "msg")
	assert.NotContains(t, entry, "level")
}

func TestAccessLogTimeIsRFC3339MillisUTC(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		LogAccess(fullAccessLogEntry())
	})

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &entry))
	timeValue, ok := entry["time"].(string)
	require.True(t, ok, "access log line has no time field")
	assert.True(t, strings.HasSuffix(timeValue, "Z"), "access log time %q is not UTC", timeValue)
	_, err := time.Parse("2006-01-02T15:04:05.000Z07:00", timeValue)
	assert.NoError(t, err, "access log time %q is not RFC 3339 with milliseconds", timeValue)
}

func TestAccessLogOmitsBackendFieldsWhenNoBackendInvolved(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		LogAccess(&AccessLogEntry{ClientIP: "10.0.0.1", Method: "GET", Path: "/", Status: 503})
	})

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &entry))
	assert.NotContains(t, entry, "backend")
	assert.NotContains(t, entry, "request_seq")
	assert.Equal(t, float64(503), entry["status"])
}

func TestAccessLogMarksShortCircuits(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		entry := fullAccessLogEntry()
		entry.ShortCircuit = true
		LogAccess(entry)
	})

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &entry))
	assert.Equal(t, true, entry["short_circuit"])
}

func TestAccessLogListsFailedBackendsInAttemptOrder(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		entry := fullAccessLogEntry()
		entry.FailedBackends = []string{"backend-3:8080", "backend-2:8080"}
		LogAccess(entry)
	})

	var entry map[string]any
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &entry))
	assert.Equal(t, []any{"backend-3:8080", "backend-2:8080"}, entry["failed_backends"])
	assert.Equal(t, "backend-1:8080", entry["backend"])
}

// A request answered on its first Attempt logs the line it logged before the Retry existed.
func TestAccessLogLineWithoutFailedBackendsIsUnchanged(t *testing.T) {
	const lineAfterTime = `"client_ip":"10.0.0.1","method":"GET","path":"/api/users","status":200,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512}`
	for _, failedBackends := range [][]string{nil, {}} {
		disableAccessLoggerOnCleanup(t)
		_, stdout := captureStreams(t, func() {
			InitAccessLogger(true)
			entry := fullAccessLogEntry()
			entry.FailedBackends = failedBackends
			LogAccess(entry)
		})

		_, afterTime, found := strings.Cut(strings.TrimSpace(stdout), `Z",`)
		require.True(t, found, "no time field in %q", stdout)
		assert.Equal(t, lineAfterTime, afterTime)
	}
}

func TestAccessLogNamesTheTrustedProxyAfterTheClientIP(t *testing.T) {
	tests := []struct {
		name              string
		setOptionalFields func(entry *AccessLogEntry)
		lineAfterTime     string
	}{
		{
			"the TCP peer is a Trusted proxy",
			func(entry *AccessLogEntry) { entry.TrustedProxy = "10.0.0.1" },
			`"client_ip":"203.0.113.9","trusted_proxy":"10.0.0.1","method":"GET","path":"/api/users","status":200,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512}`,
		},
		{
			"the TCP peer is not a Trusted proxy",
			func(*AccessLogEntry) {},
			`"client_ip":"203.0.113.9","method":"GET","path":"/api/users","status":200,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512}`,
		},
		{
			"a Trusted proxy's line with every other optional field too, one field more than the line's capacity",
			func(entry *AccessLogEntry) {
				entry.TrustedProxy = "10.0.0.1"
				entry.BackendEntry = "app:8080"
				entry.FailedBackends = []string{"backend-2:8080"}
				entry.ShortCircuit = true
			},
			`"client_ip":"203.0.113.9","trusted_proxy":"10.0.0.1","method":"GET","path":"/api/users","status":200,"backend":"backend-1:8080","request_seq":42,"backend_entry":"app:8080","failed_backends":["backend-2:8080"],"duration_ms":1.5,"bytes_out":512,"short_circuit":true}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			disableAccessLoggerOnCleanup(t)
			_, stdout := captureStreams(t, func() {
				InitAccessLogger(true)
				entry := fullAccessLogEntry()
				entry.ClientIP = "203.0.113.9"
				test.setOptionalFields(entry)
				LogAccess(entry)
			})

			_, afterTime, found := strings.Cut(strings.TrimSpace(stdout), `Z",`)
			require.True(t, found, "no time field in %q", stdout)
			assert.Equal(t, test.lineAfterTime, afterTime)
		})
	}
}

func TestAccessLogOffByDefaultAndWhenDisabled(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	t.Run("disabled explicitly", func(t *testing.T) {
		_, stdout := captureStreams(t, func() {
			InitAccessLogger(false)
			assert.False(t, AccessLogEnabled())
			LogAccess(fullAccessLogEntry())
		})
		assert.Empty(t, stdout)
	})

	t.Run("enabled reports enabled", func(t *testing.T) {
		captureStreams(t, func() {
			InitAccessLogger(true)
			assert.True(t, AccessLogEnabled())
		})
	})
}

func TestAccessLogStaysJSONWhenAppLogsAreConsole(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitLogger(config.Logging{Format: config.LoggingFormatConsole, Level: "info"})
		InitAccessLogger(true)
		LogAccess(fullAccessLogEntry())
	})

	var entry map[string]any
	assert.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(stdout)), &entry),
		"access log must stay JSON regardless of logging.format")
}

func TestReplaceAccessLoggerObservesEntries(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	observerCore, observed := observer.New(zapcore.InfoLevel)
	restore := ReplaceAccessLogger(zap.New(observerCore))
	defer restore()

	assert.True(t, AccessLogEnabled())
	LogAccess(fullAccessLogEntry())

	require.Equal(t, 1, observed.Len())
	fields := observed.All()[0].ContextMap()
	assert.Equal(t, "backend-1:8080", fields["backend"])
	assert.Equal(t, uint64(42), fields["request_seq"])

	restore()
	assert.False(t, AccessLogEnabled())
}

// lineDroppingCore is an Access log that is on and takes no line: the fields are built, and zap's encoder, whose
// sync.Pools drop objects at random under the race detector, never blurs the count.
type lineDroppingCore struct{ zapcore.Core }

func (lineDroppingCore) Enabled(zapcore.Level) bool { return true }

func (lineDroppingCore) Check(_ zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return checked
}

// One allocation, the field slice, as before LogWebSocketAccess shared LogAccess's fields.
func TestAnAccessLogLineAllocatesOnlyItsFields(t *testing.T) {
	t.Cleanup(ReplaceAccessLogger(zap.New(lineDroppingCore{zapcore.NewNopCore()})))
	entry := fullAccessLogEntry()

	assert.Equal(t, 1.0, testing.AllocsPerRun(200, func() { LogAccess(entry) }), "an answered request's line")
	assert.Equal(t, 1.0, testing.AllocsPerRun(200, func() { LogWebSocketAccess(entry, 64) }), "a WebSocket's line")
}
