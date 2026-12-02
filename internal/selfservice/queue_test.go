package selfservice

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	openuem_nats "github.com/open-uem/nats"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockExecutor struct {
	mu           sync.Mutex
	executedList []string
	delay        time.Duration
	failPkgID    string
	lastToken    uintptr
}

func (m *mockExecutor) Execute(pkg PackageItem, localPath string, userTokens ...uintptr) (string, error) {
	if m.delay > 0 {
		time.Sleep(m.delay)
	}

	m.mu.Lock()
	m.executedList = append(m.executedList, pkg.ID)
	if len(userTokens) > 0 {
		m.lastToken = userTokens[0]
	}
	m.mu.Unlock()

	if m.failPkgID == pkg.ID {
		return "", fmt.Errorf("mock execution error for %s", pkg.ID)
	}
	return "mock installation successful", nil
}

type mockReporter struct {
	mu      sync.Mutex
	actions []openuem_nats.DeployAction
}

func (r *mockReporter) ReportDeployResult(action openuem_nats.DeployAction) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.actions = append(r.actions, action)
	return nil
}

func TestInstallationQueue_SequentialFIFO(t *testing.T) {
	exec := &mockExecutor{delay: 20 * time.Millisecond}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg1 := PackageItem{ID: "pkg-1", Name: "Package 1", PackageType: "winget"}
	pkg2 := PackageItem{ID: "pkg-2", Name: "Package 2", PackageType: "winget"}
	pkg3 := PackageItem{ID: "pkg-3", Name: "Package 3", PackageType: "winget"}

	t1, err1 := q.Enqueue(pkg1)
	require.NoError(t, err1)
	assert.NotEmpty(t, t1.ID)

	t2, err2 := q.Enqueue(pkg2)
	require.NoError(t, err2)
	assert.NotEmpty(t, t2.ID)

	t3, err3 := q.Enqueue(pkg3)
	require.NoError(t, err3)
	assert.NotEmpty(t, t3.ID)

	// Wait for queue processing to complete
	require.Eventually(t, func() bool {
		st1 := q.GetStatusByPackageID("pkg-1")
		st2 := q.GetStatusByPackageID("pkg-2")
		st3 := q.GetStatusByPackageID("pkg-3")
		return st1 == StatusInstalled && st2 == StatusInstalled && st3 == StatusInstalled
	}, 3*time.Second, 20*time.Millisecond)

	exec.mu.Lock()
	defer exec.mu.Unlock()
	assert.Equal(t, []string{"pkg-1", "pkg-2", "pkg-3"}, exec.executedList)

	rep.mu.Lock()
	defer rep.mu.Unlock()
	assert.Len(t, rep.actions, 3)
	assert.Equal(t, "pkg-1", rep.actions[0].PackageId)
	assert.Equal(t, "pkg-2", rep.actions[1].PackageId)
	assert.Equal(t, "pkg-3", rep.actions[2].PackageId)
}

func TestInstallationQueue_PreventDuplicates(t *testing.T) {
	exec := &mockExecutor{delay: 100 * time.Millisecond}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-dup", Name: "Duplicate Test", PackageType: "winget"}

	t1, err := q.Enqueue(pkg)
	require.NoError(t, err)
	assert.NotNil(t, t1)

	// Enqueue again immediately while first is queued/in-progress
	t2, err := q.Enqueue(pkg)
	assert.Error(t, err)
	assert.Equal(t, t1.ID, t2.ID)
	assert.Contains(t, err.Error(), "already")
}

func TestInstallationQueue_FailureHandling(t *testing.T) {
	exec := &mockExecutor{failPkgID: "pkg-fail"}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-fail", Name: "Failing Package", PackageType: "winget"}

	t1, err := q.Enqueue(pkg)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		task, found := q.GetTask(t1.ID)
		return found && task.Status == StatusFailed
	}, 2*time.Second, 20*time.Millisecond)

	task, _ := q.GetTask(t1.ID)
	assert.Equal(t, StatusFailed, task.Status)
	assert.Contains(t, task.Error, "mock execution error")

	rep.mu.Lock()
	defer rep.mu.Unlock()
	require.Len(t, rep.actions, 1)
	assert.True(t, rep.actions[0].Failed)
}

func TestInstallationQueue_UserTokenPassed(t *testing.T) {
	exec := &mockExecutor{}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-token", Name: "Token Package", PackageType: "winget"}
	dummyToken := uintptr(12345)

	t1, err := q.Enqueue(pkg, dummyToken)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		task, found := q.GetTask(t1.ID)
		return found && task.Status == StatusInstalled
	}, 2*time.Second, 20*time.Millisecond)

	exec.mu.Lock()
	defer exec.mu.Unlock()
	assert.Equal(t, dummyToken, exec.lastToken)
}

func TestInstallationQueue_RecordInstalledBeforeStatusInstalled(t *testing.T) {
	tempDir := t.TempDir()
	store, err := NewInstalledStore(tempDir + "/installed_packages.json")
	require.NoError(t, err)
	exec := &mockExecutor{}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "", store)
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-race-check", Name: "Race Check Package", Version: "1.2.3", PackageType: "winget"}

	t1, err := q.Enqueue(pkg)
	require.NoError(t, err)

	var recordedBeforeStatus bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		task, found := q.GetTask(t1.ID)
		if found && task.Status == StatusInstalled {
			_, recordedBeforeStatus = store.GetInstalled(pkg.ID)
			break
		}
		time.Sleep(500 * time.Microsecond)
	}

	assert.True(t, recordedBeforeStatus, "Package must be recorded in installedStore BEFORE status becomes StatusInstalled")
}

func packageIDsFromTasks(tasks []InstallationTask) []string {
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		ids = append(ids, task.PackageID)
	}
	return ids
}

func tasksForPackage(tasks []InstallationTask, packageID string) []InstallationTask {
	matching := make([]InstallationTask, 0, 1)
	for _, task := range tasks {
		if task.PackageID == packageID {
			matching = append(matching, task)
		}
	}
	return matching
}

// retryExecutor fails the first attempt for every package and succeeds on
// later attempts, so a failed -> retry -> success sequence is deterministic.
type retryExecutor struct {
	mu    sync.Mutex
	calls map[string]int
}

func (e *retryExecutor) Execute(pkg PackageItem, _ string, _ ...uintptr) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls[pkg.ID]++
	if e.calls[pkg.ID] == 1 {
		return "first attempt output", fmt.Errorf("mock first attempt failure for %s", pkg.ID)
	}
	return "retry succeeded", nil
}

func TestInstallationQueue_RetryReplacesFinishedTask(t *testing.T) {
	exec := &retryExecutor{calls: make(map[string]int)}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-retry", Name: "Retry Package", PackageType: "winget"}

	first, err := q.Enqueue(pkg)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		task, found := q.GetTask(first.ID)
		return found && task.Status == StatusFailed
	}, 2*time.Second, 20*time.Millisecond)

	// Retry after the terminal failure: the failed task must be replaced, not
	// accumulated, so /api/status never sees two tasks for one package_id.
	second, err := q.Enqueue(pkg)
	require.NoError(t, err)
	require.NotEqual(t, first.ID, second.ID)

	tasks := tasksForPackage(q.GetAllTasks(), pkg.ID)
	require.Len(t, tasks, 1, "a retry must not leave the previous failed task behind")
	assert.Equal(t, second.ID, tasks[0].ID)

	resp := NewIPCDispatcher(nil, q).Dispatch(IPCRequest{Action: "get_status"})
	require.True(t, resp.Success)
	require.Len(t, tasksForPackage(resp.Tasks, pkg.ID), 1, "/api/status must expose a single task per package_id")

	require.Eventually(t, func() bool {
		task, found := q.GetTask(second.ID)
		return found && task.Status == StatusInstalled
	}, 2*time.Second, 20*time.Millisecond)

	_, found := q.GetTask(first.ID)
	assert.False(t, found, "the superseded task must not be retrievable")

	tasks = tasksForPackage(q.GetAllTasks(), pkg.ID)
	require.Len(t, tasks, 1)
	assert.Equal(t, StatusInstalled, tasks[0].Status)

	q.ClearPackageStatus(pkg.ID)

	assert.Equal(t, StatusAvailable, q.GetStatusByPackageID(pkg.ID))
	assert.Empty(t, tasksForPackage(q.GetAllTasks(), pkg.ID), "clear must remove the terminal task")
	_, found = q.GetTask(second.ID)
	assert.False(t, found)
}

func TestInstallationQueue_RetryKeepsSameNameAndOtherPackages(t *testing.T) {
	exec := &mockExecutor{failPkgID: "pkg-a"}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	// Same display name, different identity: cleanup must key on package_id and
	// must never touch the task of the other package.
	pkgA := PackageItem{ID: "pkg-a", Name: "Shared Name", PackageType: "winget"}
	pkgB := PackageItem{ID: "pkg-b", Name: "Shared Name", PackageType: "winget"}

	firstA, err := q.Enqueue(pkgA)
	require.NoError(t, err)
	firstB, err := q.Enqueue(pkgB)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		a, foundA := q.GetTask(firstA.ID)
		b, foundB := q.GetTask(firstB.ID)
		return foundA && a.Status == StatusFailed && foundB && b.Status == StatusInstalled
	}, 2*time.Second, 20*time.Millisecond)

	// Retry A (same package_id, refreshed name) while B is terminal.
	retriedA, err := q.Enqueue(PackageItem{ID: "pkg-a", Name: "Shared Name Renamed", PackageType: "winget"})
	require.NoError(t, err)

	require.Len(t, tasksForPackage(q.GetAllTasks(), pkgA.ID), 1)
	require.Len(t, tasksForPackage(q.GetAllTasks(), pkgB.ID), 1, "another package with the same name must be preserved")
	_, foundB := q.GetTask(firstB.ID)
	assert.True(t, foundB)

	require.Eventually(t, func() bool {
		a, found := q.GetTask(retriedA.ID)
		return found && a.Status == StatusFailed
	}, 2*time.Second, 20*time.Millisecond)

	// Clearing A must not remove B's finished task.
	q.ClearPackageStatus(pkgA.ID)
	assert.Empty(t, tasksForPackage(q.GetAllTasks(), pkgA.ID))
	assert.Len(t, tasksForPackage(q.GetAllTasks(), pkgB.ID), 1)
}

func TestInstallationQueue_ConcurrentRetryKeepsSingleTask(t *testing.T) {
	exec := &mockExecutor{delay: time.Millisecond}
	q := NewInstallationQueue(nil, exec, &mockReporter{}, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-concurrent-retry", Name: "Concurrent Retry", PackageType: "winget"}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = q.Enqueue(pkg)
				_ = q.GetAllTasks()
				_ = q.GetStatusByPackageID(pkg.ID)
			}
		}()
	}

	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()

	require.Eventually(t, func() bool {
		for _, task := range q.GetAllTasks() {
			if task.PackageID == pkg.ID && taskIsActiveForTest(task.Status) {
				return false
			}
		}
		return true
	}, 5*time.Second, 10*time.Millisecond)

	assert.LessOrEqual(t, len(tasksForPackage(q.GetAllTasks(), pkg.ID)), 1, "retries must never accumulate tasks for one package_id")
}

func TestInstallationQueue_ClearPackageStatusAfterUninstall(t *testing.T) {
	exec := &mockExecutor{}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-uninstall", Name: "Uninstall Package", PackageType: "winget"}

	task, err := q.Enqueue(pkg)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return q.GetStatusByPackageID(pkg.ID) == StatusInstalled
	}, 2*time.Second, 20*time.Millisecond)

	require.Contains(t, packageIDsFromTasks(q.GetAllTasks()), pkg.ID)

	q.ClearPackageStatus(pkg.ID)

	assert.Equal(t, StatusAvailable, q.GetStatusByPackageID(pkg.ID), "status queries must not report installed after the package is uninstalled")
	assert.NotContains(t, packageIDsFromTasks(q.GetAllTasks()), pkg.ID, "uninstalled package task must be forgotten")

	_, found := q.GetTask(task.ID)
	assert.False(t, found, "task for an uninstalled package must not be retrievable")
}

func TestInstallationQueue_ClearPackageStatusKeepsActiveTask(t *testing.T) {
	exec := &mockExecutor{delay: 250 * time.Millisecond}
	rep := &mockReporter{}

	q := NewInstallationQueue(nil, exec, rep, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{ID: "pkg-active", Name: "Active Package", PackageType: "winget"}

	_, err := q.Enqueue(pkg)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return q.GetStatusByPackageID(pkg.ID) != StatusAvailable
	}, 2*time.Second, 5*time.Millisecond)

	q.ClearPackageStatus(pkg.ID)
	assert.NotEqual(t, StatusAvailable, q.GetStatusByPackageID(pkg.ID), "an in-flight installation must not be cleared")
}

// TestInstallationQueue_ConcurrentProductCodeSnapshot drives the worker while
// other goroutines snapshot every mutable task field (GetAllTasks, GetTask,
// GetStatusByPackageID) and re-enqueue the same package. It is meant to be run
// under `go test -race`: the worker writes ProductCode after a successful MSI
// installation and that write must be serialized with every snapshot.
func TestInstallationQueue_ConcurrentProductCodeSnapshot(t *testing.T) {
	cache := t.TempDir()
	dl, err := NewDownloader(cache, nil)
	require.NoError(t, err)

	const id = "pkg-msi-race"
	// Minimal OLE/CFBF header so the cached file passes ValidateInstaller. The
	// ProductCode value is empty on non-Windows, but the field write still races
	// if it is not synchronized.
	buf := make([]byte, 512)
	buf[0], buf[1], buf[2], buf[3] = 0xD0, 0xCF, 0x11, 0xE0
	sum := sha256.Sum256(buf)

	pkgDir := filepath.Join(cache, id)
	require.NoError(t, os.MkdirAll(pkgDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(pkgDir, id+".msi"), buf, 0600))

	exec := &mockExecutor{delay: time.Millisecond}
	q := NewInstallationQueue(dl, exec, &mockReporter{}, "agent-test", "")
	defer q.Stop()

	pkg := PackageItem{
		ID:          id,
		Name:        "MSI race probe",
		PackageType: "msi",
		SHA256:      hex.EncodeToString(sum[:]),
		DownloadURL: "https://example.invalid/x.msi",
	}

	first, err := q.Enqueue(pkg)
	require.NoError(t, err)
	require.NotEmpty(t, first.ID)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = q.GetAllTasks()
				_, _ = q.GetTask(first.ID)
				_ = q.GetStatusByPackageID(id)
				_, _ = q.Enqueue(pkg)
			}
		}()
	}

	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		_, _ = q.Enqueue(pkg)
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()

	exec.mu.Lock()
	executed := len(exec.executedList)
	exec.mu.Unlock()
	assert.Greater(t, executed, 0, "probe must actually reach the MSI ProductCode write path")
}

func taskIsActiveForTest(status JobStatus) bool {
	switch status {
	case StatusQueued, StatusDownloading, StatusInstalling:
		return true
	}
	return false
}

func TestSelfServiceEXEUsesExactPackageAndVerifiedLocalInstaller(t *testing.T) {
	payload := append(buildRealisticPEHeader(128), []byte("sample EXE bytes")...)
	hash := sha256.Sum256(payload)
	pkg := PackageItem{
		ID: "02eb384e-27a7-4144-90c9-35776c51968b", Name: "Example", PackageType: "exe", SourceType: "upload",
		SHA256: hex.EncodeToString(hash[:]), SilentArgs: "/quiet", ExecContext: "system",
	}
	pkg.DownloadURL = "/api/v1/packages/download/" + pkg.ID
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != pkg.DownloadURL {
			t.Errorf("unexpected download path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	downloader, err := NewDownloader(t.TempDir(), server.Client())
	require.NoError(t, err)
	executor := executorFunc(func(got PackageItem, path string, _ ...uintptr) (string, error) {
		assert.Equal(t, pkg, got)
		assert.Equal(t, ".exe", filepath.Ext(path))
		content, err := os.ReadFile(path)
		assert.Equal(t, payload, content)
		return "EXE installer invoked", err
	})
	queue := NewInstallationQueue(downloader, executor, nil, "agent-test", server.URL)
	defer queue.Stop()
	job, err := queue.Enqueue(pkg)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		state, found := queue.GetTask(job.ID)
		return found && state.Status == StatusInstalled && state.Output == "EXE installer invoked"
	}, 2*time.Second, 20*time.Millisecond)
}

type executorFunc func(PackageItem, string, ...uintptr) (string, error)

func (f executorFunc) Execute(pkg PackageItem, path string, tokens ...uintptr) (string, error) {
	return f(pkg, path, tokens...)
}
