package reload

import (
	"path/filepath"
	"testing"

	"github.com/aaydin-tr/divisor/core/types"
	"github.com/aaydin-tr/divisor/pkg/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// resolvingTarget reports the Backends a load balancer with Resolved entries added and removed.
type resolvingTarget struct{ appliedReload types.AppliedReload }

func (r resolvingTarget) ApplyReload(*config.ReloadPlan) types.AppliedReload { return r.appliedReload }

func TestReloadAppliedNamesTheResolvedAddressesTheTargetAddedAndRemoved(t *testing.T) {
	logs := observeLogs(t)
	path := filepath.Join(t.TempDir(), "config.yaml")
	writeConfigFile(t, path, "port: 8000\nbackends:\n  - url: app:8080\n    resolve: true\n  - url: other:8080\n")
	target := resolvingTarget{appliedReload: types.AppliedReload{
		AddedBackendAddresses:   []string{"10.0.1.1:9000", "10.0.1.2:9000"},
		RemovedBackendAddresses: []string{"10.0.0.1:8080", "10.0.0.2:8080"},
		KeptBackendCount:        1,
	}}
	reloader := NewReloader(path, prepareRunningConfig(t, path), target)

	writeConfigFile(t, path, "port: 8000\nbackends:\n  - url: api:9000\n    resolve: true\n  - url: other:8080\n")
	require.NoError(t, reloader.Reload(TriggerSIGHUP))

	applied := logs.FilterMessage("Reload applied").All()
	require.Len(t, applied, 1)
	assert.Equal(t, []any{"10.0.1.1:9000", "10.0.1.2:9000"}, applied[0].ContextMap()["added_backends"])
	assert.Equal(t, []any{"10.0.0.1:8080", "10.0.0.2:8080"}, applied[0].ContextMap()["removed_backends"])
	assert.Equal(t, int64(1), applied[0].ContextMap()["kept_backends"])
}
