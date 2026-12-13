package logger

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const observabilityGuidePath = "../../docs/observability.md"

const accessLogFieldsHeading = "### Access log fields"

var documentedFieldRow = regexp.MustCompile("(?m)^\\| `([a-z_]+)` \\|")

func accessLogFieldsDocumentedInObservabilityGuide(t *testing.T) []string {
	t.Helper()
	guide, err := os.ReadFile(observabilityGuidePath)
	require.NoError(t, err)

	guideText := strings.ReplaceAll(string(guide), "\r\n", "\n")
	_, section, found := strings.Cut(guideText, accessLogFieldsHeading+"\n")
	require.True(t, found, "%s has no %q section", observabilityGuidePath, accessLogFieldsHeading)
	if nextHeading := strings.Index(section, "\n#"); nextHeading >= 0 {
		section = section[:nextHeading]
	}

	var fields []string
	for _, row := range documentedFieldRow.FindAllStringSubmatch(section, -1) {
		fields = append(fields, row[1])
	}
	return fields
}

func accessLogFieldsEmittedWhenEveryFieldIsSet(t *testing.T) []string {
	t.Helper()
	disableAccessLoggerOnCleanup(t)
	_, stdout := captureStreams(t, func() {
		InitAccessLogger(true)
		entry := fullAccessLogEntry()
		entry.TrustedProxy = "10.0.0.1"
		entry.BackendEntry = "app:8080"
		entry.FailedBackends = []string{"backend-2:8080"}
		entry.ShortCircuit = true
		LogAccess(entry)
		entry.ShortCircuit = false
		LogWebSocketAccess(entry, 77)
	})

	fieldSet := map[string]bool{}
	for _, rawLine := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var line map[string]any
		require.NoError(t, json.Unmarshal([]byte(rawLine), &line))
		for field := range line {
			fieldSet[field] = true
		}
	}
	fields := make([]string, 0, len(fieldSet))
	for field := range fieldSet {
		fields = append(fields, field)
	}
	return fields
}

func TestObservabilityGuideDocumentsEveryAccessLogField(t *testing.T) {
	assert.ElementsMatch(t,
		accessLogFieldsEmittedWhenEveryFieldIsSet(t),
		accessLogFieldsDocumentedInObservabilityGuide(t),
		"the Access log field table in %s must list exactly the fields the Access log emits", observabilityGuidePath)
}
