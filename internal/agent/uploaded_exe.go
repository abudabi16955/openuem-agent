package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/open-uem/nats"
	"github.com/open-uem/openuem-agent/internal/agent/dsc"
)

func uploadedEXETaskID(key string) (int, error) {
	parts := strings.Split(key, "_")
	if len(parts) != 3 || parts[0] != "task" {
		return 0, errors.New("invalid EXE task name")
	}
	id, idErr := strconv.Atoi(parts[1])
	version, versionErr := strconv.Atoi(parts[2])
	if idErr != nil || versionErr != nil || id <= 0 || version <= 0 || fmt.Sprintf("task_%d_%d", id, version) != key {
		return 0, errors.New("invalid EXE task ID or version")
	}
	return id, nil
}

type exeRegistryEntry struct {
	name    string
	version string
}

func detectUploadedEXE(identity nats.EXERegistryIdentity, entries []exeRegistryEntry, scanErr error) (bool, error) {
	if scanErr != nil {
		return false, fmt.Errorf("EXE registry detection is unknown: %w", scanErr)
	}
	name := strings.TrimSpace(identity.DisplayName)
	version := strings.TrimSpace(identity.DisplayVersion)
	if name == "" || version == "" {
		return false, errors.New("EXE registry detection requires an exact name and version")
	}
	var matches int
	var foundVersion string
	for _, entry := range entries {
		if strings.EqualFold(name, strings.TrimSpace(entry.name)) {
			matches++
			foundVersion = strings.TrimSpace(entry.version)
		}
	}
	switch {
	case matches > 1:
		return false, errors.New("EXE registry detection is unknown: multiple entries match the name")
	case matches == 0:
		return false, nil
	case foundVersion == "":
		return false, errors.New("EXE registry detection is unknown: the matching entry has no version")
	case !strings.EqualFold(version, foundVersion):
		return false, errors.New("EXE registry detection is unknown: a different version is installed")
	default:
		return true, nil
	}
}

func (a *Agent) runUploadedEXEProfileTasks(profileID int, descriptors map[string]nats.UploadedEXEPackage, taskControlPath string, taskControl *dsc.TaskControl, force bool,
	execute func(string, nats.UploadedEXEPackage, string, *dsc.TaskControl, bool) (string, error)) []nats.TaskReport {
	keys := slices.Collect(maps.Keys(descriptors))
	slices.SortFunc(keys, func(left, right string) int {
		if order := cmp.Compare(descriptors[left].Order, descriptors[right].Order); order != 0 {
			return order
		}
		return strings.Compare(left, right)
	})
	reports := make([]nats.TaskReport, 0, len(keys))
	for _, key := range keys {
		taskID, err := uploadedEXETaskID(key)
		if err != nil {
			log.Printf("[WARN]: rejecting invalid uploaded EXE profile task %q: %v", key, err)
			continue
		}
		start := time.Now().Format(time.RFC3339Nano)
		if err := a.SendTaskStartReport(&nats.TaskStartReport{
			ProfileID: profileID, AgentID: a.Config.UUID, TaskID: taskID, Name: key, StartTime: start,
		}); err != nil {
			log.Printf("[ERROR]: could not send task start report for %s: %v", key, err)
		}
		output, err := execute(key, descriptors[key], taskControlPath, taskControl, force)
		report := nats.TaskReport{Name: key, StartTime: start, EndTime: time.Now().Format(time.RFC3339Nano), StdOut: output}
		if err != nil {
			report.Failed = true
			report.Timeout = errors.Is(err, context.DeadlineExceeded)
			report.StdErr = err.Error()
		}
		reports = append(reports, report)
	}
	return reports
}
