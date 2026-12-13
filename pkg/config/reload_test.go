package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/aaydin-tr/divisor/internal/testcert"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const runningConfigYAML = `
port: 8000
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
`

func runningConfig(t *testing.T, yaml string) *Config {
	t.Helper()
	cfg, err := ParseConfig([]byte(yaml))
	require.NoError(t, err)
	require.NoError(t, cfg.PrepareConfig())
	return cfg
}

func TestPlanReloadAppliesBackendSetChanges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		running         string
		next            string
		kept            []KeptEntry
		added           []int
		removed         []int
		probeSettingsUp bool
	}{
		{
			name:    "unchanged config is a no-op",
			next:    runningConfigYAML,
			kept:    []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			added:   nil,
			removed: nil,
		},
		{
			name: "an added entry is an added Backend",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
  - url: c:8080
`,
			kept:  []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			added: []int{2},
		},
		{
			name: "a dropped entry is a removed Backend",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: b:8080
`,
			kept:    []KeptEntry{{RunningPosition: 1, NextPosition: 0}},
			removed: []int{0},
		},
		{
			name: "a changed entry is a removed Backend plus an added one",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
    health_check_path: /health
`,
			kept:    []KeptEntry{{RunningPosition: 0, NextPosition: 0}},
			added:   []int{1},
			removed: []int{1},
		},
		{
			name: "reordered entries keep their Backends",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: b:8080
  - url: a:8080
`,
			kept: []KeptEntry{{RunningPosition: 1, NextPosition: 0}, {RunningPosition: 0, NextPosition: 1}},
		},
		{
			name: "an entry spelled differently but normalizing the same is kept",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: http://a:8080/
  - url: b:8080
`,
			kept: []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
		},
		{
			name: "a second copy of a listed address is one more Backend",
			next: `
port: 8000
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
  - url: a:8080
`,
			kept:  []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			added: []int{2},
		},
		{
			name: "health_checker_time is a Probe setting",
			next: `
port: 8000
health_checker_time: 5s
backends:
  - url: a:8080
  - url: b:8080
`,
			kept:            []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			probeSettingsUp: true,
		},
		{
			name: "health_checker_timeout is a Probe setting",
			next: `
port: 8000
health_checker_time: 30s
health_checker_timeout: 1s
backends:
  - url: a:8080
  - url: b:8080
`,
			kept:            []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			probeSettingsUp: true,
		},
		{
			name: "a health_checker_timeout above health_checker_time is accepted",
			next: `
port: 8000
health_checker_time: 1s
health_checker_timeout: 10s
backends:
  - url: a:8080
  - url: b:8080
`,
			kept:            []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			probeSettingsUp: true,
		},
		{
			name: "writing out a default the running config left unset is no change",
			next: `
host: 0.0.0.0
port: 8000
type: round-robin
health_checker_time: 30s
monitoring:
  host: localhost
  port: "8001"
backends:
  - url: a:8080
  - url: b:8080
`,
			kept: []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
		},
		{
			name: "w-round-robin grows from one Backend to several",
			running: `
port: 8000
type: w-round-robin
backends:
  - url: a:8080
`,
			next: `
port: 8000
type: w-round-robin
backends:
  - url: a:8080
    weight: 1
  - url: b:8080
    weight: 2
`,
			kept:  []KeptEntry{{RunningPosition: 0, NextPosition: 0}},
			added: []int{1},
		},
		{
			name: "w-round-robin shrinks from several Backends to one",
			running: `
port: 8000
type: w-round-robin
backends:
  - url: a:8080
    weight: 1
  - url: b:8080
    weight: 2
`,
			next: `
port: 8000
type: w-round-robin
backends:
  - url: a:8080
`,
			kept:    []KeptEntry{{RunningPosition: 0, NextPosition: 0}},
			removed: []int{1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			running := runningConfigYAML
			if tt.running != "" {
				running = tt.running
			}

			plan, err := PlanReload(runningConfig(t, running), []byte(tt.next))

			require.NoError(t, err)
			assert.Equal(t, tt.kept, plan.KeptEntries)
			assert.Equal(t, tt.added, plan.AddedEntryNextPositions)
			assert.Equal(t, tt.removed, plan.RemovedEntryRunningPositions)
			assert.Equal(t, tt.probeSettingsUp, plan.ProbeSettingsChanged)
			require.NotNil(t, plan.NextConfig)
			assert.NotNil(t, plan.NextConfig.HealthCheckerFunc, "the next config comes back prepared")
		})
	}
}

func TestPlanReloadRejectsRestartOnlyKeys(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		running     string
		next        string
		changedKeys []string
	}{
		{
			name: "listener port",
			next: `
port: 9000
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"port"},
		},
		{
			name: "balancer type",
			next: `
port: 8000
type: random
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"type"},
		},
		{
			name: "a nested server key is named in full",
			next: `
port: 8000
health_checker_time: 30s
server:
  proxy_timeout: 5s
  http2:
    max_concurrent_streams: 10
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.http2.max_concurrent_streams", "server.proxy_timeout"},
		},
		{
			name: "the Retry switch",
			next: `
port: 8000
health_checker_time: 30s
server:
  disable_retry: true
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.disable_retry"},
		},
		{
			name: "the WebSockets switch",
			next: `
port: 8000
health_checker_time: 30s
server:
  disable_websockets: true
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.disable_websockets"},
		},
		{
			name: "the WebSocket idle timeout",
			next: `
port: 8000
health_checker_time: 30s
server:
  websocket_idle_timeout: 20m
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.websocket_idle_timeout"},
		},
		{
			name: "the Host the Backend receives",
			next: `
port: 8000
health_checker_time: 30s
server:
  host_header: backend
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.host_header"},
		},
		{
			name: "the header ip-hash hashes",
			running: `
port: 8000
type: ip-hash
health_checker_time: 30s
backends:
  - url: a:8080
  - url: b:8080
`,
			next: `
port: 8000
type: ip-hash
health_checker_time: 30s
ip_hash:
  header: X-Tenant-ID
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"ip_hash.header"},
		},
		{
			name: "trusting a proxy",
			next: `
port: 8000
health_checker_time: 30s
server:
  trusted_proxies: [10.0.0.0/8]
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.trusted_proxies"},
		},
		{
			name: "changing a Trusted proxy",
			running: `
port: 8000
health_checker_time: 30s
server:
  trusted_proxies: [10.0.0.0/8, 192.168.1.10]
backends:
  - url: a:8080
  - url: b:8080
`,
			next: `
port: 8000
health_checker_time: 30s
server:
  trusted_proxies: [10.0.0.0/8, 192.168.1.11]
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"server.trusted_proxies"},
		},
		{
			name: "logging, monitoring, custom headers and middlewares",
			next: `
port: 8000
health_checker_time: 30s
logging:
  level: debug
monitoring:
  port: "9001"
  disabled: true
custom_headers:
  X-Client: $remote_addr
middlewares:
  - name: m
    code: x
backends:
  - url: a:8080
  - url: b:8080
`,
			changedKeys: []string{"custom_headers", "logging.level", "middlewares", "monitoring.disabled", "monitoring.port"},
		},
		{
			name: "a restart-only key rejects the Backend changes made alongside it",
			next: `
port: 9000
health_checker_time: 5s
backends:
  - url: c:8080
`,
			changedKeys: []string{"port"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			running := runningConfigYAML
			if tt.running != "" {
				running = tt.running
			}

			plan, err := PlanReload(runningConfig(t, running), []byte(tt.next))

			assert.Nil(t, plan)
			var restartRequired *RestartRequiredError
			require.ErrorAs(t, err, &restartRequired)
			assert.Equal(t, tt.changedKeys, restartRequired.ChangedKeys)
			for _, key := range tt.changedKeys {
				assert.Contains(t, err.Error(), key, "the rejection names every offending key")
			}
		})
	}
}

func TestPlanReloadRejectsInvalidConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		next    string
		because error
	}{
		{name: "empty file", next: ""},
		{name: "unparseable YAML", next: "port: 8000\nbackends: [\n"},
		{name: "unknown key", next: "port: 8000\nbakends:\n  - url: a:8080\n"},
		{name: "no backends", next: "port: 8000\nbackends: []\n"},
		{name: "invalid backend url", next: "port: 8000\nbackends:\n  - url: https://a:8443\n"},
		{name: "invalid Probe setting", next: "port: 8000\nhealth_checker_timeout: -1s\nbackends:\n  - url: a:8080\n"},
		{name: "health_check_path without a leading slash", next: "port: 8000\nbackends:\n  - url: a:8080\n    health_check_path: health\n"},
		{name: "an ip_hash header under another type", next: "port: 8000\nip_hash:\n  header: X-Tenant-ID\nbackends:\n  - url: a:8080\n", because: ErrIPHashOptionWithoutIPHash},
		{name: "a Trusted proxy entry that does not parse", next: "port: 8000\nserver:\n  trusted_proxies: [10.0.0.300]\nbackends:\n  - url: a:8080\n"},
		{name: "weight above the bound", next: "port: 8000\ntype: w-round-robin\nbackends:\n  - url: a:8080\n    weight: 1\n  - url: b:8080\n    weight: 1001\n"},
		{name: "cert_file without key_file", next: "port: 8000\nserver:\n  cert_file: /etc/divisor/cert.pem\nbackends:\n  - url: a:8080\n", because: ErrCertFileWithoutKeyFile},
		{name: "key_file without cert_file", next: "port: 8000\nserver:\n  key_file: /etc/divisor/key.pem\nbackends:\n  - url: a:8080\n", because: ErrKeyFileWithoutCertFile},
		{name: "HTTP/2 without TLS", next: "port: 8000\nserver:\n  http_version: http2\nbackends:\n  - url: a:8080\n", because: ErrHttp2WithoutTls},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			plan, err := PlanReload(runningConfig(t, runningConfigYAML), []byte(tt.next))

			assert.Nil(t, plan)
			assert.ErrorIs(t, err, ErrReloadInvalidConfig)
			if tt.because != nil {
				assert.ErrorIs(t, err, tt.because)
			}
		})
	}
}

// tlsConfigYAML is a config serving TLS from certPath and keyPath in front of backendURLs.
func tlsConfigYAML(certPath, keyPath string, backendURLs ...string) string {
	configYAML := fmt.Sprintf("port: 8000\nserver:\n  cert_file: '%s'\n  key_file: '%s'\nbackends:\n",
		filepath.ToSlash(certPath), filepath.ToSlash(keyPath))
	for _, backendURL := range backendURLs {
		configYAML += "  - url: " + backendURL + "\n"
	}
	return configYAML
}

func TestPlanReloadAppliesBackendChangesWhateverTheCertificateFilesHold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                  string
		leaveCertificateFiles func(t *testing.T, certPath, keyPath string)
	}{
		{
			name: "the certificate and key on disk do not match",
			leaveCertificateFiles: func(t *testing.T, _, keyPath string) {
				_, otherKeyPath, err := testcert.Write(t.TempDir())
				require.NoError(t, err)
				otherKey, err := os.ReadFile(otherKeyPath)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(keyPath, otherKey, 0o600))
			},
		},
		{
			name: "the certificate file does not exist",
			leaveCertificateFiles: func(t *testing.T, certPath, _ string) {
				require.NoError(t, os.Remove(certPath))
			},
		},
		{
			name: "the key file does not exist",
			leaveCertificateFiles: func(t *testing.T, _, keyPath string) {
				require.NoError(t, os.Remove(keyPath))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			certPath, keyPath, err := testcert.Write(t.TempDir())
			require.NoError(t, err)
			running := runningConfig(t, tlsConfigYAML(certPath, keyPath, "a:8080"))
			tt.leaveCertificateFiles(t, certPath, keyPath)

			plan, err := PlanReload(running, []byte(tlsConfigYAML(certPath, keyPath, "a:8080", "b:8080")))

			require.NoError(t, err)
			assert.Equal(t, []KeptEntry{{RunningPosition: 0, NextPosition: 0}}, plan.KeptEntries)
			assert.Equal(t, []int{1}, plan.AddedEntryNextPositions)
		})
	}
}

func TestPlanReloadRejectsChangedCertificatePaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		next       func(certPath, keyPath, otherDir string) string
		changedKey string
	}{
		{
			name: "cert_file",
			next: func(_, keyPath, otherDir string) string {
				return tlsConfigYAML(filepath.Join(otherDir, "cert.pem"), keyPath, "a:8080")
			},
			changedKey: "server.cert_file",
		},
		{
			name: "key_file",
			next: func(certPath, _, otherDir string) string {
				return tlsConfigYAML(certPath, filepath.Join(otherDir, "key.pem"), "a:8080")
			},
			changedKey: "server.key_file",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			certPath, keyPath, err := testcert.Write(t.TempDir())
			require.NoError(t, err)
			running := runningConfig(t, tlsConfigYAML(certPath, keyPath, "a:8080"))
			directoryWithNoCertificateFilesYet := t.TempDir()

			plan, err := PlanReload(running, []byte(tt.next(certPath, keyPath, directoryWithNoCertificateFilesYet)))

			assert.Nil(t, plan)
			var restartRequired *RestartRequiredError
			require.ErrorAs(t, err, &restartRequired)
			assert.Equal(t, []string{tt.changedKey}, restartRequired.ChangedKeys)
			assert.ErrorContains(t, err, tt.changedKey)
		})
	}
}
