package core

import (
	"fmt"
	"testing"

	"github.com/aaydin-tr/divisor/internal/proxy"
	"github.com/aaydin-tr/divisor/mocks"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func TestIPHashOnAHeaderSendsEachTenantToOneBackendFromAnyClientIP(t *testing.T) {
	backends := []*recordingBackend{newRecordingBackend(t), newRecordingBackend(t), newRecordingBackend(t)}
	cfg := balancerConfig(config.IPHashType, alwaysAlive, backends[0].address(), backends[1].address(), backends[2].address())
	cfg.IPHash.Header = "X-Tenant-ID"
	balancer := NewBalancer(cfg, nil, proxy.NewProxyClient)
	defer balancer.Shutdown() //nolint:errcheck
	serve := balancer.Serve()

	backendServing := func(tenant, clientIP string) *recordingBackend {
		servedBefore := make([]int, len(backends))
		for i, backend := range backends {
			servedBefore[i] = len(backend.servedRequests())
		}
		ctx := mocks.RequestFrom(clientIP)
		ctx.Request.Header.Set("X-Tenant-ID", tenant)
		serve(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		for i, backend := range backends {
			if len(backend.servedRequests()) > servedBefore[i] {
				return backend
			}
		}
		t.Fatalf("no Backend served %s from %s", tenant, clientIP)
		return nil
	}

	tenantsServed := map[*recordingBackend]int{}
	for tenantNumber := range 30 {
		tenant := fmt.Sprintf("tenant-%d", tenantNumber)
		first := backendServing(tenant, "10.0.0.1")
		for _, clientIP := range []string{"10.0.0.2", "192.0.2.7", "2001:db8::1"} {
			assert.Same(t, first, backendServing(tenant, clientIP), "%s from %s", tenant, clientIP)
		}
		tenantsServed[first]++
	}
	assert.Len(t, tenantsServed, len(backends), "tenants spread over every Backend")
}
