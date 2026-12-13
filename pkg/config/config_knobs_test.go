package config

import (
	"crypto/tls"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"testing"
	"time"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/pkg/trustedproxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func oneBackendConfig() Config {
	return Config{Backends: []Backend{{Url: "localhost:8080"}}, Port: "8000"}
}

// The client server accepts outside traffic, so its host defaults to 0.0.0.0;
// monitoring exposure stays opt-in behind the localhost default.
func TestDefaultBindAddresses(t *testing.T) {
	t.Parallel()

	config := oneBackendConfig()
	assert.NoError(t, config.PrepareConfig())
	assert.Equal(t, "0.0.0.0", config.Host)
	assert.Equal(t, "localhost", config.Monitoring.Host)
}

func TestMonitoringServerRunsUnlessDisabled(t *testing.T) {
	t.Parallel()

	const requiredKeys = "port: 8000\nbackends:\n  - url: localhost:8080\n"

	byDefault, err := ParseConfig([]byte(requiredKeys))
	assert.NoError(t, err)
	assert.NoError(t, byDefault.PrepareConfig())
	assert.False(t, byDefault.Monitoring.Disabled)

	disabled, err := ParseConfig([]byte(requiredKeys + "monitoring:\n  disabled: true\n"))
	assert.NoError(t, err)
	assert.NoError(t, disabled.PrepareConfig())
	assert.True(t, disabled.Monitoring.Disabled)
}

func TestGracefulShutdownTimeout(t *testing.T) {
	t.Parallel()

	t.Run("unset means the default", func(t *testing.T) {
		server := Server{}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, DefaultGracefulShutdownTimeout, server.GracefulShutdownTimeout)
	})

	t.Run("a set value passes unchanged", func(t *testing.T) {
		server := Server{GracefulShutdownTimeout: 5 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 5*time.Second, server.GracefulShutdownTimeout)
	})

	t.Run("a negative value fails naming the key", func(t *testing.T) {
		server := Server{GracefulShutdownTimeout: -time.Second}
		err := server.prepareServer(readCertificateFiles)
		assert.ErrorIs(t, err, ErrInvalidGracefulShutdownTimeout)
		assert.Contains(t, err.Error(), "server.graceful_shutdown_timeout")
	})
}

func TestHeaderBufferSizes(t *testing.T) {
	t.Parallel()

	t.Run("unset or negative means the default", func(t *testing.T) {
		for _, size := range []int{0, -1} {
			server := Server{ReadBufferSize: size, WriteBufferSize: size}
			assert.NoError(t, server.prepareServer(readCertificateFiles))
			assert.Equal(t, DefaultReadBufferSize, server.ReadBufferSize)
			assert.Equal(t, DefaultWriteBufferSize, server.WriteBufferSize)
		}
	})

	t.Run("set values pass unchanged", func(t *testing.T) {
		server := Server{ReadBufferSize: 16384, WriteBufferSize: 8192}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 16384, server.ReadBufferSize)
		assert.Equal(t, 8192, server.WriteBufferSize)
	})
}

func TestConnectionCaps(t *testing.T) {
	t.Parallel()

	t.Run("unset or negative means unlimited", func(t *testing.T) {
		for _, cap := range []int{0, -1} {
			server := Server{MaxConnsPerIP: cap, MaxRequestsPerConn: cap}
			assert.NoError(t, server.prepareServer(readCertificateFiles))
			assert.Equal(t, DefaultMaxConnsPerIP, server.MaxConnsPerIP)
			assert.Equal(t, DefaultMaxRequestsPerConn, server.MaxRequestsPerConn)
		}
	})

	t.Run("set values pass unchanged", func(t *testing.T) {
		server := Server{MaxConnsPerIP: 100, MaxRequestsPerConn: 1000}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 100, server.MaxConnsPerIP)
		assert.Equal(t, 1000, server.MaxRequestsPerConn)
	})
}

func TestTLSMinVersion(t *testing.T) {
	t.Parallel()

	t.Run("unset keeps the runtime default", func(t *testing.T) {
		server := Server{}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, uint16(0), server.TLSMinVersionValue())
	})

	t.Run("1.2 maps to tls.VersionTLS12", func(t *testing.T) {
		server := Server{TLSMinVersion: "1.2"}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, uint16(tls.VersionTLS12), server.TLSMinVersionValue())
	})

	t.Run("1.3 maps to tls.VersionTLS13", func(t *testing.T) {
		server := Server{TLSMinVersion: "1.3"}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, uint16(tls.VersionTLS13), server.TLSMinVersionValue())
	})

	for _, rejected := range []string{"1.1", "1.0", "tls1.2", "13", "TLSv1.3"} {
		t.Run("rejects "+rejected, func(t *testing.T) {
			server := Server{TLSMinVersion: rejected}
			err := server.prepareServer(readCertificateFiles)
			assert.ErrorIs(t, err, ErrInvalidTLSMinVersion)
			assert.Contains(t, err.Error(), rejected)
		})
	}

	t.Run("an unquoted YAML 1.2 still parses as a string", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:8080\nserver:\n  tls_min_version: 1.2\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, uint16(tls.VersionTLS12), config.Server.TLSMinVersionValue())
	})
}

func TestHTTP2MaxConcurrentStreams(t *testing.T) {
	t.Parallel()

	t.Run("unset or negative means Go's own default", func(t *testing.T) {
		for _, streams := range []int{0, -1} {
			server := Server{HTTP2: HTTP2Config{MaxConcurrentStreams: streams}}
			assert.NoError(t, server.prepareServer(readCertificateFiles))
			assert.Equal(t, 250, server.HTTP2.MaxConcurrentStreams)
		}
	})

	t.Run("set values pass unchanged up to the largest Go honors", func(t *testing.T) {
		for _, streams := range []int{1, 1000, math.MaxInt32} {
			server := Server{HTTP2: HTTP2Config{MaxConcurrentStreams: streams}}
			assert.NoError(t, server.prepareServer(readCertificateFiles))
			assert.Equal(t, streams, server.HTTP2.MaxConcurrentStreams)
		}
	})

	t.Run("a value Go would silently replace fails naming the key", func(t *testing.T) {
		if strconv.IntSize == 32 {
			t.Skip("no int exceeds math.MaxInt32 on a 32-bit target")
		}
		aboveLargestHonored := math.MaxInt32
		aboveLargestHonored++
		server := Server{HTTP2: HTTP2Config{MaxConcurrentStreams: aboveLargestHonored}}
		err := server.prepareServer(readCertificateFiles)
		assert.ErrorIs(t, err, ErrInvalidHTTP2MaxConcurrentStreams)
		assert.Contains(t, err.Error(), "server.http2.max_concurrent_streams")
	})

	t.Run("parses from the nested server.http2 section", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:8080\nserver:\n  http2:\n    max_concurrent_streams: 500\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 500, config.Server.HTTP2.MaxConcurrentStreams)
	})

	t.Run("a non-integer value fails at parse", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:8080\nserver:\n  http2:\n    max_concurrent_streams: lots\n")
		_, err := ParseConfigFile(path)
		assert.ErrorContains(t, err, "line 6")
	})
}

func TestDNSCacheDuration(t *testing.T) {
	t.Parallel()

	t.Run("unset means the default", func(t *testing.T) {
		server := Server{}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, DefaultDNSCacheDuration, server.DNSCacheDuration)
	})

	t.Run("a set value passes unchanged", func(t *testing.T) {
		server := Server{DNSCacheDuration: 2 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 2*time.Second, server.DNSCacheDuration)
	})

	t.Run("a negative value fails naming the key", func(t *testing.T) {
		server := Server{DNSCacheDuration: -time.Second}
		err := server.prepareServer(readCertificateFiles)
		assert.ErrorIs(t, err, ErrInvalidDNSCacheDuration)
		assert.Contains(t, err.Error(), "server.dns_cache_duration")
	})

	t.Run("is copied onto every backend for the proxy dialer", func(t *testing.T) {
		config := Config{
			Backends: []Backend{{Url: "localhost:2000"}, {Url: "localhost:3000"}},
			Port:     "8000",
			Server:   Server{DNSCacheDuration: 2 * time.Second},
		}
		assert.NoError(t, config.PrepareConfig())
		for _, b := range config.Backends {
			assert.Equal(t, 2*time.Second, b.DNSCacheDuration)
		}
	})
}

func TestHealthCheckerTimeout(t *testing.T) {
	t.Parallel()

	t.Run("unset means the default", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 5*time.Second, config.HealthCheckerTimeout)
	})

	t.Run("a set value passes unchanged", func(t *testing.T) {
		config := oneBackendConfig()
		config.HealthCheckerTimeout = 12 * time.Second
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 12*time.Second, config.HealthCheckerTimeout)
	})

	t.Run("a value above health_checker_time is accepted", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nhealth_checker_time: 2s\nhealth_checker_timeout: 10s\nbackends:\n  - url: localhost:8080\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 2*time.Second, config.HealthCheckerTime)
		assert.Equal(t, 10*time.Second, config.HealthCheckerTimeout)
	})

	t.Run("a negative value fails naming the key", func(t *testing.T) {
		config := oneBackendConfig()
		config.HealthCheckerTimeout = -time.Second
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, ErrInvalidHealthCheckerTimeout)
		assert.Contains(t, err.Error(), "health_checker_timeout")
	})
}

func TestHealthCheckStatus(t *testing.T) {
	t.Parallel()

	t.Run("unset accepts any 2xx or 3xx", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, types.AnySuccessOrRedirect, config.Backends[0].HealthCheckStatus)
	})

	for _, accepted := range []types.ExpectedProbeStatus{200, 204, 302, 599} {
		t.Run(fmt.Sprintf("accepts %d", accepted), func(t *testing.T) {
			config := oneBackendConfig()
			config.Backends[0].HealthCheckStatus = accepted
			assert.NoError(t, config.PrepareConfig())
			assert.Equal(t, accepted, config.Backends[0].HealthCheckStatus)
		})
	}

	for _, rejected := range []types.ExpectedProbeStatus{-1, 100, 199, 600, 999} {
		t.Run(fmt.Sprintf("rejects %d naming the key and the backend index", rejected), func(t *testing.T) {
			config := oneBackendConfig()
			config.Backends = append(config.Backends, Backend{Url: "localhost:8081", HealthCheckStatus: rejected})
			err := config.PrepareConfig()
			assert.ErrorIs(t, err, ErrInvalidHealthCheckStatus)
			assert.Contains(t, err.Error(), "health_check_status")
			assert.Contains(t, err.Error(), "index 1")
			assert.Contains(t, err.Error(), fmt.Sprintf("got %d", rejected))
		})
	}

	t.Run("parses from YAML", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nhealth_checker_timeout: 10s\nbackends:\n  - url: localhost:8080\n    health_check_status: 204\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 10*time.Second, config.HealthCheckerTimeout)
		assert.Equal(t, types.ExpectedProbeStatus(204), config.Backends[0].HealthCheckStatus)
	})
}

func TestHealthCheckPath(t *testing.T) {
	t.Parallel()

	t.Run("unset probes the root path", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, "http://localhost:8080/", config.Backends[0].ProbeURLAt(config.Backends[0].Url))
	})

	t.Run("accepts a path starting with a slash", func(t *testing.T) {
		config := oneBackendConfig()
		config.Backends[0].HealthCheckPath = "/health"
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, "http://localhost:8080/health", config.Backends[0].ProbeURLAt(config.Backends[0].Url))
	})

	t.Run("rejects a path without a leading slash naming the key and the backend index", func(t *testing.T) {
		config := oneBackendConfig()
		config.Backends = append(config.Backends, Backend{Url: "localhost:8081", HealthCheckPath: "health"})
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, ErrInvalidHealthCheckPath)
		assert.Contains(t, err.Error(), "health_check_path")
		assert.Contains(t, err.Error(), "index 1")
		assert.Contains(t, err.Error(), `got "health"`)
	})
}

func TestBackendWeight(t *testing.T) {
	t.Parallel()

	t.Run("accepts the bound", func(t *testing.T) {
		config := Config{Backends: []Backend{
			{Url: "localhost:8080", Weight: 1},
			{Url: "localhost:8081", Weight: 1000},
		}, Type: WeightedRoundRobinType, Port: "8000"}
		assert.NoError(t, config.PrepareConfig())
	})

	t.Run("rejects a weight above the bound naming the key and the backend index", func(t *testing.T) {
		config := Config{Backends: []Backend{
			{Url: "localhost:8080", Weight: 1},
			{Url: "localhost:8081", Weight: 1000000000},
		}, Type: WeightedRoundRobinType, Port: "8000"}
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, ErrBackendWeightTooLarge)
		assert.Contains(t, err.Error(), "weight must not exceed 1000")
		assert.Contains(t, err.Error(), "index 1")
		assert.Contains(t, err.Error(), "got 1000000000")
	})

	t.Run("bounds the weight once every weight is divided by their greatest common divisor", func(t *testing.T) {
		config := Config{Backends: []Backend{
			{Url: "localhost:8080", Weight: 5000},
			{Url: "localhost:8081", Weight: 10000},
		}, Type: WeightedRoundRobinType, Port: "8000"}
		assert.NoError(t, config.PrepareConfig())

		config = Config{Backends: []Backend{
			{Url: "localhost:8080", Weight: 2},
			{Url: "localhost:8081", Weight: 2002},
		}, Type: WeightedRoundRobinType, Port: "8000"}
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, ErrBackendWeightTooLarge)
		assert.Contains(t, err.Error(), "index 1")
		assert.Contains(t, err.Error(), "got 2002")
		assert.Contains(t, err.Error(), "1001 after dividing every weight by their greatest common divisor 2")
	})

	t.Run("is not bounded under a Balancer that ignores weight", func(t *testing.T) {
		for _, balancerType := range []string{RoundRobinType, RandomType, IPHashType, LeastConnectionType, LeastResponseTimeType} {
			config := Config{Backends: []Backend{
				{Url: "localhost:8080", Weight: 5000},
			}, Type: balancerType, Port: "8000"}
			assert.NoError(t, config.PrepareConfig(), balancerType)
		}
	})
}

func TestStreaming(t *testing.T) {
	t.Parallel()

	t.Run("is off unless enabled", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.False(t, config.Server.Streaming)
		assert.False(t, config.Backends[0].Streaming)
	})

	t.Run("parses from the server section and reaches every backend", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\n  - url: localhost:3000\nserver:\n  streaming: true\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.True(t, config.Server.Streaming)
		for _, b := range config.Backends {
			assert.True(t, b.Streaming)
		}
	})
}

func TestRetry(t *testing.T) {
	t.Parallel()

	t.Run("is on unless disabled", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.False(t, config.Server.DisableRetry)
	})

	t.Run("disable_retry parses from the server section", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\nserver:\n  disable_retry: true\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.True(t, config.Server.DisableRetry)
	})
}

func TestWebSockets(t *testing.T) {
	t.Parallel()

	t.Run("are on unless disabled", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.False(t, config.Server.DisableWebSockets)
	})

	t.Run("disable_websockets parses from the server section", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\nserver:\n  disable_websockets: true\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.True(t, config.Server.DisableWebSockets)
	})
}

func TestHostHeader(t *testing.T) {
	t.Parallel()

	t.Run("forwards the client's Host unless set", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, "client", config.Server.HostHeader)
	})

	for _, value := range []string{"client", "backend"} {
		t.Run(value+" parses from the server section", func(t *testing.T) {
			path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\nserver:\n  host_header: "+value+"\n")
			config, err := ParseConfigFile(path)
			assert.NoError(t, err)
			assert.NoError(t, config.PrepareConfig())
			assert.Equal(t, value, config.Server.HostHeader)
		})
	}

	t.Run("any other value is a startup error naming both accepted values", func(t *testing.T) {
		config := oneBackendConfig()
		config.Server.HostHeader = "Backend"
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, ErrInvalidHostHeader)
		assert.ErrorContains(t, err, `server.host_header must be client or backend, got "Backend"`)
	})
}

func TestIPHashHeader(t *testing.T) {
	t.Parallel()

	t.Run("parses from the ip_hash section under type ip-hash", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\ntype: ip-hash\nip_hash:\n  header: X-Tenant-ID\nbackends:\n  - url: localhost:2000\n")
		config, err := ParseConfigFile(path)
		require.NoError(t, err)
		require.NoError(t, config.PrepareConfig())
		assert.Equal(t, "X-Tenant-ID", config.IPHash.Header)
	})

	t.Run("hashes the Client IP alone unless set", func(t *testing.T) {
		config := oneBackendConfig()
		config.Type = IPHashType
		require.NoError(t, config.PrepareConfig())
		assert.Empty(t, config.IPHash.Header)
	})

	for _, headerName := range []string{"Host", "Authorization", "x-api-key", "Connection", "!#$%&'*+-.^_`|~09az"} {
		t.Run("any header-name token is accepted: "+headerName, func(t *testing.T) {
			config := oneBackendConfig()
			config.Type = IPHashType
			config.IPHash.Header = headerName
			assert.NoError(t, config.PrepareConfig())
		})
	}

	for _, headerName := range []string{"X Tenant", "X-Tenant:", " X-Tenant", "Tenant\r\nX", "X-Ténant", "(X)"} {
		t.Run(fmt.Sprintf("a name that is not a header-name token is a startup error naming the key: %q", headerName), func(t *testing.T) {
			config := oneBackendConfig()
			config.Type = IPHashType
			config.IPHash.Header = headerName
			err := config.PrepareConfig()
			assert.ErrorIs(t, err, ErrInvalidIPHashHeader)
			assert.ErrorContains(t, err, fmt.Sprintf("ip_hash.header must be a header name, got %q", headerName))
		})
	}

	for _, balancerType := range []string{RoundRobinType, WeightedRoundRobinType, RandomType, LeastConnectionType, LeastResponseTimeType} {
		t.Run("is a startup error under "+balancerType, func(t *testing.T) {
			config := oneBackendConfig()
			config.Type = balancerType
			config.IPHash.Header = "X-Tenant-ID"
			err := config.PrepareConfig()
			assert.ErrorIs(t, err, ErrIPHashOptionWithoutIPHash)
			assert.ErrorContains(t, err, fmt.Sprintf("ip_hash.header needs type: ip-hash, got type %s", balancerType))
		})
	}

	t.Run("is a startup error under the default type", func(t *testing.T) {
		config := oneBackendConfig()
		config.IPHash.Header = "X-Tenant-ID"
		assert.ErrorIs(t, config.PrepareConfig(), ErrIPHashOptionWithoutIPHash)
	})
}

func TestTrustedProxies(t *testing.T) {
	t.Parallel()

	t.Run("trusts no peer unless set", func(t *testing.T) {
		config := oneBackendConfig()
		assert.NoError(t, config.PrepareConfig())
		assert.Empty(t, config.Server.TrustedProxies)
		assert.False(t, config.Server.TrustedProxyList.Contains(netip.MustParseAddr("127.0.0.1")))
	})

	t.Run("CIDRs and bare addresses, IPv4 and IPv6, parse from the server section", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\nserver:\n  trusted_proxies:\n    - 10.0.0.0/8\n    - 192.168.1.10\n    - fd00::/8\n    - ::1\n")
		config, err := ParseConfigFile(path)
		require.NoError(t, err)
		require.NoError(t, config.PrepareConfig())
		assert.Equal(t, []string{"10.0.0.0/8", "192.168.1.10", "fd00::/8", "::1"}, config.Server.TrustedProxies)
		for _, trustedPeer := range []string{"10.1.2.3", "192.168.1.10", "fd00::5", "::1", "::ffff:10.0.0.5"} {
			assert.True(t, config.Server.TrustedProxyList.Contains(netip.MustParseAddr(trustedPeer)), trustedPeer)
		}
		for _, untrustedPeer := range []string{"11.0.0.1", "192.168.1.11", "fe00::1", "::2"} {
			assert.False(t, config.Server.TrustedProxyList.Contains(netip.MustParseAddr(untrustedPeer)), untrustedPeer)
		}
	})

	t.Run("an entry that does not parse is a startup error naming its index", func(t *testing.T) {
		config := oneBackendConfig()
		config.Server.TrustedProxies = []string{"10.0.0.0/8", "::1", "10.0.0.0/33"}
		err := config.PrepareConfig()
		assert.ErrorIs(t, err, trustedproxy.ErrInvalidEntry)
		assert.ErrorContains(t, err, `server.trusted_proxies: entry at index 2 is neither a CIDR nor an IP address, got "10.0.0.0/33"`)
	})
}

func TestStreamIdleTimeout(t *testing.T) {
	t.Parallel()

	t.Run("unset means the default, never unlimited", func(t *testing.T) {
		server := Server{}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 5*time.Minute, server.StreamIdleTimeout)
	})

	t.Run("a set value passes unchanged", func(t *testing.T) {
		server := Server{StreamIdleTimeout: 30 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 30*time.Second, server.StreamIdleTimeout)
	})

	t.Run("a negative value fails naming the key", func(t *testing.T) {
		server := Server{StreamIdleTimeout: -time.Second}
		err := server.prepareServer(readCertificateFiles)
		assert.ErrorIs(t, err, ErrInvalidStreamIdleTimeout)
		assert.Contains(t, err.Error(), "server.stream_idle_timeout")
	})

	t.Run("parses from the server section and reaches every backend", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\n  - url: localhost:3000\nserver:\n  stream_idle_timeout: 45s\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		for _, b := range config.Backends {
			assert.Equal(t, 45*time.Second, b.StreamIdleTimeout)
		}
	})
}

func TestWebSocketIdleTimeout(t *testing.T) {
	t.Parallel()

	t.Run("unset means the default, never unlimited", func(t *testing.T) {
		server := Server{}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 5*time.Minute, server.WebSocketIdleTimeout)
	})

	t.Run("zero means the default", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\nserver:\n  websocket_idle_timeout: 0s\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 5*time.Minute, config.Server.WebSocketIdleTimeout)
	})

	t.Run("a set value passes unchanged", func(t *testing.T) {
		server := Server{WebSocketIdleTimeout: 30 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 30*time.Second, server.WebSocketIdleTimeout)
	})

	t.Run("a negative value fails with an error of its own naming the key", func(t *testing.T) {
		server := Server{WebSocketIdleTimeout: -time.Second}
		err := server.prepareServer(readCertificateFiles)
		assert.ErrorIs(t, err, ErrInvalidWebSocketIdleTimeout)
		assert.NotErrorIs(t, err, ErrInvalidStreamIdleTimeout)
		assert.Contains(t, err.Error(), "server.websocket_idle_timeout")
	})

	t.Run("is its own key: stream_idle_timeout leaves it alone", func(t *testing.T) {
		path := writeConfig(t, "port: \"8000\"\nbackends:\n  - url: localhost:2000\n  - url: localhost:3000\nserver:\n  stream_idle_timeout: 45s\n  websocket_idle_timeout: 20m\n")
		config, err := ParseConfigFile(path)
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		for _, b := range config.Backends {
			assert.Equal(t, 45*time.Second, b.StreamIdleTimeout)
			assert.Equal(t, 20*time.Minute, b.WebSocketIdleTimeout, "it reaches every backend")
		}
	})
}

// A client that sends its headers slowly, or idles on a keep-alive connection, must not hold it
// forever on defaults; a slow upload still may, since read_timeout stays unlimited.
func TestClientConnectionTimeoutsAreBoundedByDefault(t *testing.T) {
	t.Parallel()

	t.Run("unset means 10s for headers, 120s idle, an unlimited request read", func(t *testing.T) {
		config, err := ParseConfig([]byte("port: 8000\nbackends:\n  - url: localhost:8080\n"))
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 10*time.Second, config.Server.ReadHeaderTimeout)
		assert.Equal(t, 120*time.Second, config.Server.IdleTimeout)
		assert.Zero(t, config.Server.ReadTimeout)
	})

	t.Run("set values pass unchanged", func(t *testing.T) {
		config, err := ParseConfig([]byte("port: 8000\nbackends:\n  - url: localhost:8080\nserver:\n  read_header_timeout: 3s\n  idle_timeout: 30s\n"))
		assert.NoError(t, err)
		assert.NoError(t, config.PrepareConfig())
		assert.Equal(t, 3*time.Second, config.Server.ReadHeaderTimeout)
		assert.Equal(t, 30*time.Second, config.Server.IdleTimeout)
	})

	t.Run("a shorter read_timeout bounds the headers too", func(t *testing.T) {
		server := Server{ReadTimeout: 2 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 2*time.Second, server.ReadHeaderTimeout)

		server = Server{ReadTimeout: 5 * time.Second, ReadHeaderTimeout: 30 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 5*time.Second, server.ReadHeaderTimeout)

		server = Server{ReadTimeout: time.Minute}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 10*time.Second, server.ReadHeaderTimeout)
	})

	t.Run("idle_timeout no longer follows read_timeout", func(t *testing.T) {
		server := Server{ReadTimeout: 5 * time.Second}
		assert.NoError(t, server.prepareServer(readCertificateFiles))
		assert.Equal(t, 120*time.Second, server.IdleTimeout)
	})

	t.Run("a negative value fails naming the key", func(t *testing.T) {
		for key, server := range map[string]Server{
			"server.read_header_timeout": {ReadHeaderTimeout: -time.Second},
			"server.idle_timeout":        {IdleTimeout: -time.Second},
		} {
			err := server.prepareServer(readCertificateFiles)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), key)
		}
	})
}

// Response batching only helps on 2 CPUs or fewer, so above that the config keeps it off,
// even when it is left on.
func TestResponseBatchingStaysOffAboveTwoCPUs(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                        string
		gomaxprocs                  int
		configuredDisable           bool
		wantDisableResponseBatching bool
	}{
		{"left on, one CPU", 1, false, false},
		{"turned off, one CPU", 1, true, true},
		{"left on, two CPUs", 2, false, false},
		{"turned off, two CPUs", 2, true, true},
		{"left on, three CPUs", 3, false, true},
		{"left on, four CPUs", 4, false, true},
		{"turned off, four CPUs", 4, true, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			server := Server{DisableResponseBatching: test.configuredDisable}
			server.disableResponseBatchingAboveTwoCPUs(test.gomaxprocs)
			assert.Equal(t, test.wantDisableResponseBatching, server.DisableResponseBatching)
		})
	}
}
