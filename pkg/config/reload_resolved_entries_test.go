package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const runningResolvedEntryYAML = `
port: 8000
backends:
  - url: app:8080
    resolve: true
  - url: other:8080
`

func TestPlanReloadWithResolvedEntries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                   string
		running                string
		next                   string
		kept                   []KeptEntry
		added                  []int
		removed                []int
		resolveIntervalChanged bool
	}{
		{
			name: "resolve turned on is a removed entry plus an added one",
			running: `
port: 8000
backends:
  - url: app:8080
`,
			next: `
port: 8000
backends:
  - url: app:8080
    resolve: true
`,
			added:   []int{0},
			removed: []int{0},
		},
		{
			name: "resolve turned off is a removed entry plus an added one",
			next: `
port: 8000
backends:
  - url: app:8080
  - url: other:8080
`,
			kept:    []KeptEntry{{RunningPosition: 1, NextPosition: 1}},
			added:   []int{0},
			removed: []int{0},
		},
		{
			name: "an unchanged Resolved entry that moved is kept",
			next: `
port: 8000
backends:
  - url: other:8080
  - url: new:8080
  - url: app:8080
    resolve: true
`,
			kept:  []KeptEntry{{RunningPosition: 1, NextPosition: 0}, {RunningPosition: 0, NextPosition: 2}},
			added: []int{1},
		},
		{
			name: "a Resolved entry with a changed health_check_path is a removed entry plus an added one",
			next: `
port: 8000
backends:
  - url: app:8080
    resolve: true
    health_check_path: /health
  - url: other:8080
`,
			kept:    []KeptEntry{{RunningPosition: 1, NextPosition: 1}},
			added:   []int{0},
			removed: []int{0},
		},
		{
			name: "a changed resolve_interval is planned, not rejected",
			next: `
port: 8000
resolve_interval: 30s
backends:
  - url: app:8080
    resolve: true
  - url: other:8080
`,
			kept:                   []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
			resolveIntervalChanged: true,
		},
		{
			name: "writing out the default resolve_interval is no change",
			next: `
port: 8000
resolve_interval: 5s
backends:
  - url: app:8080
    resolve: true
  - url: other:8080
`,
			kept: []KeptEntry{{RunningPosition: 0, NextPosition: 0}, {RunningPosition: 1, NextPosition: 1}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			running := runningResolvedEntryYAML
			if tt.running != "" {
				running = tt.running
			}

			plan, err := PlanReload(runningConfig(t, running), []byte(tt.next))

			require.NoError(t, err)
			assert.Equal(t, tt.kept, plan.KeptEntries)
			assert.Equal(t, tt.added, plan.AddedEntryNextPositions)
			assert.Equal(t, tt.removed, plan.RemovedEntryRunningPositions)
			assert.Equal(t, tt.resolveIntervalChanged, plan.ResolveIntervalChanged)
			assert.False(t, plan.ProbeSettingsChanged)
		})
	}
}

func TestPlanReloadRejectsANegativeResolveIntervalAsInvalid(t *testing.T) {
	t.Parallel()

	plan, err := PlanReload(runningConfig(t, runningResolvedEntryYAML), []byte("port: 8000\nresolve_interval: -1s\nbackends:\n  - url: app:8080\n    resolve: true\n"))

	assert.Nil(t, plan)
	assert.ErrorIs(t, err, ErrReloadInvalidConfig)
	assert.ErrorIs(t, err, ErrInvalidResolveInterval)
}
