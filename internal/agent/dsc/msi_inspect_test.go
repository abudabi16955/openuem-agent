package dsc

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestVersionsMatch(t *testing.T) {
	tests := []struct {
		name     string
		v1       string
		v2       string
		expected bool
	}{
		{"exact match", "1.2.3", "1.2.3", true},
		{"trailing zero match 4 segments", "1.2.3", "1.2.3.0", true},
		{"trailing zeros both sides", "1.2.0.0", "1.2", true},
		{"different minor", "1.2.3", "1.3.3", false},
		{"different patch", "1.2.3", "1.2.4", false},
		{"empty v1 matches anything", "", "1.2.3", true},
		{"empty v2 matches anything", "1.2.3", "", true},
		{"both empty", "", "", true},
		{"alphanumeric matching", "1.0-beta", "1.0-beta", true},
		{"alphanumeric mismatch", "1.0-beta", "1.0-rc", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, VersionsMatch(tt.v1, tt.v2))
		})
	}
}

func TestRemoveTaskFromSuccess(t *testing.T) {
	tmpDir := t.TempDir()
	taskControlPath := tmpDir + "/tasks.json"

	tc := &TaskControl{
		Success: []string{"task_1", "task_2", "task_3"},
	}

	err := RemoveTaskFromSuccess("task_2", taskControlPath, tc)
	assert.NoError(t, err)
	assert.Equal(t, []string{"task_1", "task_3"}, tc.Success)

	// Non-existent task ID does not fail
	err = RemoveTaskFromSuccess("task_999", taskControlPath, tc)
	assert.NoError(t, err)
	assert.Equal(t, []string{"task_1", "task_3"}, tc.Success)
}
