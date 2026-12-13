package logger

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func lineAfterTime(t *testing.T, stdout string) string {
	t.Helper()
	_, afterTime, found := strings.Cut(strings.TrimSpace(stdout), `Z",`)
	require.True(t, found, "no time field in %q", stdout)
	return afterTime
}

func TestAWebSocketsAccessLogLineEndsWithTheBytesWrittenToTheBackend(t *testing.T) {
	tests := []struct {
		name              string
		setOptionalFields func(entry *AccessLogEntry)
		bytesIn           int64
		lineAfterTime     string
	}{
		{
			"a WebSocket",
			func(*AccessLogEntry) {},
			77,
			`"client_ip":"10.0.0.1","method":"GET","path":"/api/users","status":101,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512,"bytes_in":77}`,
		},
		{
			"a WebSocket that carried nothing to its Backend",
			func(*AccessLogEntry) {},
			0,
			`"client_ip":"10.0.0.1","method":"GET","path":"/api/users","status":101,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512,"bytes_in":0}`,
		},
		{
			"a WebSocket with every other optional field, one field more than the line's capacity",
			func(entry *AccessLogEntry) {
				entry.TrustedProxy = "10.0.0.5"
				entry.BackendEntry = "app:8080"
				entry.FailedBackends = []string{"backend-2:8080"}
			},
			77,
			`"client_ip":"10.0.0.1","trusted_proxy":"10.0.0.5","method":"GET","path":"/api/users","status":101,"backend":"backend-1:8080","request_seq":42,"backend_entry":"app:8080","failed_backends":["backend-2:8080"],"duration_ms":1.5,"bytes_out":512,"bytes_in":77}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			disableAccessLoggerOnCleanup(t)
			_, stdout := captureStreams(t, func() {
				InitAccessLogger(true)
				entry := fullAccessLogEntry()
				entry.Status = 101
				test.setOptionalFields(entry)
				LogWebSocketAccess(entry, test.bytesIn)
			})

			assert.Equal(t, test.lineAfterTime, lineAfterTime(t, stdout))
		})
	}
}

func TestEveryLineButAWebSocketsHasNoBytesIn(t *testing.T) {
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		LogAccess(fullAccessLogEntry())
	})

	assert.Equal(t,
		`"client_ip":"10.0.0.1","method":"GET","path":"/api/users","status":200,"backend":"backend-1:8080","request_seq":42,"duration_ms":1.5,"bytes_out":512}`,
		lineAfterTime(t, stdout))
}
