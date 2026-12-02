package agent

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/agent/dsc"
)

func TestUploadedEXEProfileDispatcher(t *testing.T) {
	a := &Agent{}
	control := &dsc.TaskControl{}
	descriptors := map[string]nats.UploadedEXEPackage{
		"task_12_10": {PackageID: "example-a", Order: 2},
		"task_5_4":   {PackageID: "example-b", Order: 1},
		"task_12":    {PackageID: "malformed"},
		"task_05_4":  {PackageID: "noncanonical"},
		"winget":     {},
		"msi":        {},
	}
	var calls []string
	reports := a.runUploadedEXEProfileTasks(9, descriptors, "tasks.json", control, true, func(name string, descriptor nats.UploadedEXEPackage, path string, tc *dsc.TaskControl, force bool) (string, error) {
		calls = append(calls, name)
		if descriptor != descriptors[name] || path != "tasks.json" || tc != control || !force {
			t.Fatalf("unexpected execution arguments: %q %+v", name, descriptor)
		}
		if name == "task_5_4" {
			return "", context.DeadlineExceeded
		}
		return "installed", nil
	})
	if !slices.Equal(calls, []string{"task_5_4", "task_12_10"}) {
		t.Fatalf("unexpected dispatch: %v", calls)
	}
	if len(reports) != 2 || reports[0].Name != "task_5_4" || !reports[0].Failed || !reports[0].Timeout ||
		reports[1].Name != "task_12_10" || reports[1].Failed || reports[1].StdOut != "installed" {
		t.Fatalf("unexpected reports: %+v", reports)
	}
}

func TestUploadedEXERegistryDetectionFailsClosed(t *testing.T) {
	identity := nats.EXERegistryIdentity{DisplayName: "Example", DisplayVersion: "1.0"}
	tests := []struct {
		name      string
		entries   []exeRegistryEntry
		scanErr   error
		installed bool
		unknown   bool
	}{
		{name: "exact", entries: []exeRegistryEntry{{"example", "1.0"}}, installed: true},
		{name: "similar names are distinct", entries: []exeRegistryEntry{{"Other Example", "1.0"}, {"Example Plus", "1.0"}}},
		{name: "collision", entries: []exeRegistryEntry{{"Example", "1.0"}, {"Example", "2.0"}}, unknown: true},
		{name: "version missing", entries: []exeRegistryEntry{{"Example", ""}}, unknown: true},
		{name: "different version", entries: []exeRegistryEntry{{"Example", "2.0"}}, unknown: true},
		{name: "partial scan", entries: []exeRegistryEntry{{"Example", "1.0"}}, scanErr: errors.New("access denied"), unknown: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := detectUploadedEXE(identity, test.entries, test.scanErr)
			if got != test.installed || (err != nil) != test.unknown {
				t.Fatalf("installed=%v, error=%v", got, err)
			}
		})
	}
}
