package selfservice

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	openuem_nats "github.com/open-uem/nats"
)

// JobStatus represents the state of a package installation task.
type JobStatus string

const (
	StatusAvailable   JobStatus = "available"
	StatusQueued      JobStatus = "queued"
	StatusDownloading JobStatus = "downloading"
	StatusInstalling  JobStatus = "installing"
	StatusInstalled   JobStatus = "installed"
	StatusFailed      JobStatus = "failed"
)

// InstallationTask describes an installation job in the queue.
type InstallationTask struct {
	ID          string      `json:"id"`
	PackageID   string      `json:"package_id"`
	Package     PackageItem `json:"package"`
	Status      JobStatus   `json:"status"`
	Error       string      `json:"error,omitempty"`
	Output      string      `json:"output,omitempty"`
	ProductCode string      `json:"-"`
	CreatedAt   time.Time   `json:"created_at"`
	StartedAt   *time.Time  `json:"started_at,omitempty"`
	FinishedAt  *time.Time  `json:"finished_at,omitempty"`
	UserToken   uintptr     `json:"-"`
}

// InstallationQueue coordinates sequential FIFO processing of package installations.
type InstallationQueue struct {
	// stateMu serializes install completion with uninstall state cleanup so a
	// removal confirmation cannot erase a package recorded by a concurrent
	// install. Lock order: stateMu, then installedStore.mu/queue.mu.
	stateMu        sync.Mutex
	mu             sync.RWMutex
	tasks          map[string]*InstallationTask
	packageTasks   map[string]*InstallationTask
	queueChan      chan *InstallationTask
	downloader     *Downloader
	executor       Executor
	reporter       DeployReporter
	agentID        string
	consoleBaseURL string
	installedStore *InstalledStore
	quitChan       chan struct{}
	wg             sync.WaitGroup
	msiTimeout     time.Duration
}

// NewInstallationQueue creates a new FIFO installation queue.
func NewInstallationQueue(
	downloader *Downloader,
	executor Executor,
	reporter DeployReporter,
	agentID string,
	consoleBaseURL string,
	store ...*InstalledStore,
) *InstallationQueue {
	if executor == nil {
		executor = NewWindowsExecutor(30 * time.Minute)
	}

	var s *InstalledStore
	if len(store) > 0 {
		s = store[0]
	}

	q := &InstallationQueue{
		tasks:          make(map[string]*InstallationTask),
		packageTasks:   make(map[string]*InstallationTask),
		queueChan:      make(chan *InstallationTask, 100),
		downloader:     downloader,
		executor:       executor,
		reporter:       reporter,
		agentID:        agentID,
		consoleBaseURL: consoleBaseURL,
		installedStore: s,
		quitChan:       make(chan struct{}),
		msiTimeout:     10 * time.Minute,
	}

	q.wg.Add(1)
	go q.workerLoop()

	return q
}

// SetConsoleBaseURL dynamically updates the console base URL for package downloads.
func (q *InstallationQueue) SetConsoleBaseURL(url string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.consoleBaseURL = url
}

// Enqueue adds a package installation request to the FIFO queue.
func (q *InstallationQueue) Enqueue(pkg PackageItem, userTokens ...uintptr) (*InstallationTask, error) {
	var userToken uintptr
	if len(userTokens) > 0 {
		userToken = userTokens[0]
	}

	q.mu.Lock()
	defer q.mu.Unlock()

	// Prevent duplicate active installs of the same package
	if existing, exists := q.packageTasks[pkg.ID]; exists {
		if isActiveStatus(existing.Status) {
			closeToken(userToken)
			cp := *existing
			return &cp, fmt.Errorf("package %s is already %s", pkg.Name, existing.Status)
		}
	}

	// A retry replaces the previous finished attempt atomically. Without this
	// the failed task stays in q.tasks and /api/status reports both the old
	// Failed entry and the new one for the same package_id.
	q.pruneFinishedTasksLocked(pkg.ID)

	task := &InstallationTask{
		ID:        uuid.New().String(),
		PackageID: pkg.ID,
		Package:   pkg,
		Status:    StatusQueued,
		CreatedAt: time.Now(),
		UserToken: userToken,
	}

	q.tasks[task.ID] = task
	q.packageTasks[pkg.ID] = task

	select {
	case q.queueChan <- task:
		log.Printf("[INFO]: enqueued package %s (%s) for installation [TaskID: %s]", pkg.Name, pkg.ID, task.ID)
		// Return a snapshot instead of the live task: the worker mutates the
		// queued task and callers serialize the returned value (IPC response).
		cp := *task
		return &cp, nil
	default:
		task.Status = StatusFailed
		task.Error = "installation queue is full"
		closeToken(userToken)
		return nil, fmt.Errorf("installation queue is full")
	}
}

// GetTask returns a task by its ID.
func (q *InstallationQueue) GetTask(taskID string) (*InstallationTask, bool) {
	q.mu.RLock()
	defer q.mu.RUnlock()
	task, exists := q.tasks[taskID]
	if !exists {
		return nil, false
	}
	cp := *task
	return &cp, true
}

// GetStatusByPackageID returns the latest status for a package.
func (q *InstallationQueue) GetStatusByPackageID(packageID string) JobStatus {
	q.mu.RLock()
	defer q.mu.RUnlock()
	if task, exists := q.packageTasks[packageID]; exists {
		return task.Status
	}
	return StatusAvailable
}

// ClearPackageStatus forgets the in-memory installation tasks for a package so
// that status queries stop reporting an installation that no longer exists on
// the endpoint. It is used after a self-service uninstall and is safe to call
// for unknown packages. Tasks that are still queued, downloading or installing
// are left untouched, and only the given package_id is affected.
func (q *InstallationQueue) ClearPackageStatus(packageID string) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.pruneFinishedTasksLocked(packageID)
}

// isActiveStatus reports whether a task is still owned by the worker and must
// not be replaced or forgotten.
func isActiveStatus(status JobStatus) bool {
	switch status {
	case StatusQueued, StatusDownloading, StatusInstalling:
		return true
	}
	return false
}

// pruneFinishedTasksLocked removes every terminal task of packageID from both
// indexes, leaving in-flight tasks and other packages untouched. Caller must
// hold q.mu.
func (q *InstallationQueue) pruneFinishedTasksLocked(packageID string) {
	for id, task := range q.tasks {
		if task != nil && task.PackageID == packageID && !isActiveStatus(task.Status) {
			delete(q.tasks, id)
		}
	}

	if task, exists := q.packageTasks[packageID]; exists {
		if task == nil || !isActiveStatus(task.Status) {
			delete(q.packageTasks, packageID)
		}
	}
}

// GetAllTasks returns a list of all known installation tasks.
func (q *InstallationQueue) GetAllTasks() []InstallationTask {
	q.mu.RLock()
	defer q.mu.RUnlock()

	list := make([]InstallationTask, 0, len(q.tasks))
	for _, t := range q.tasks {
		list = append(list, *t)
	}
	return list
}

// Stop shuts down the installation queue and waits for the worker to finish.
func (q *InstallationQueue) Stop() {
	close(q.quitChan)
	q.wg.Wait()

	// Drain any remaining unexecuted tasks and close user tokens (S-16)
	for {
		select {
		case task := <-q.queueChan:
			if task != nil {
				q.mu.Lock()
				token := task.UserToken
				task.UserToken = 0
				q.mu.Unlock()
				if token != 0 {
					closeToken(token)
				}
			}
		default:
			return
		}
	}
}

func (q *InstallationQueue) workerLoop() {
	defer q.wg.Done()

	for {
		select {
		case <-q.quitChan:
			return
		case task, ok := <-q.queueChan:
			if !ok {
				return
			}
			q.processTask(task)
		}
	}
}

func (q *InstallationQueue) processTask(task *InstallationTask) {
	defer func() {
		q.mu.Lock()
		token := task.UserToken
		task.UserToken = 0
		q.mu.Unlock()
		if token != 0 {
			closeToken(token)
		}
	}()

	now := time.Now()
	q.mu.Lock()
	task.StartedAt = &now
	task.Status = StatusDownloading
	q.mu.Unlock()

	var localFilePath string
	var err error

	// Download installer if not a winget package
	if !strings.EqualFold(task.Package.PackageType, "winget") {
		if q.downloader != nil {
			q.mu.RLock()
			consoleBaseURL := q.consoleBaseURL
			q.mu.RUnlock()
			localFilePath, err = q.downloader.Download(task.Package, consoleBaseURL)
			if err != nil {
				q.finishTask(task, StatusFailed, "", fmt.Sprintf("download failed: %v", err))
				return
			}
		} else {
			q.finishTask(task, StatusFailed, "", "downloader not configured")
			return
		}
	}

	// For MSI packages, acquire Global\_MSIExecute mutex to avoid error 1618
	if strings.EqualFold(task.Package.PackageType, "msi") {
		releaseMutex, err := WaitForMSIExecuteMutex(q.msiTimeout)
		if err != nil {
			q.finishTask(task, StatusFailed, "", fmt.Sprintf("waiting for Windows Installer mutex failed: %v", err))
			return
		}
		defer releaseMutex()
	}

	q.mu.Lock()
	task.Status = StatusInstalling
	q.mu.Unlock()

	log.Printf("[INFO]: executing installation for package %s (%s)", task.Package.Name, task.Package.PackageType)
	q.mu.RLock()
	userToken := task.UserToken
	q.mu.RUnlock()
	output, err := q.executor.Execute(task.Package, localFilePath, userToken)
	if err != nil {
		log.Printf("[ERROR]: installation failed for package %s: %v", task.Package.Name, err)
		q.finishTask(task, StatusFailed, output, err.Error())
		return
	}

	if strings.EqualFold(task.Package.PackageType, "msi") && localFilePath != "" {
		// Read the ProductCode outside the lock (file I/O) and publish it under
		// q.mu like every other mutable InstallationTask field.
		productCode := MSIProductCode(localFilePath)
		q.mu.Lock()
		task.ProductCode = productCode
		q.mu.Unlock()
	}

	log.Printf("[INFO]: installation succeeded for package %s", task.Package.Name)
	q.finishTask(task, StatusInstalled, output, "")
}

func (q *InstallationQueue) finishTask(task *InstallationTask, status JobStatus, output, errMsg string) {
	finished := time.Now()

	// Take a consistent snapshot of the mutable fields before touching the
	// installed store. ProductCode is set by processTask under q.mu.
	q.mu.RLock()
	productCode := task.ProductCode
	q.mu.RUnlock()

	q.stateMu.Lock()

	// Persist installed package record in installed_packages.json strictly BEFORE
	// updating task.Status to StatusInstalled to eliminate race condition where
	// frontend sees StatusInstalled before the package is recorded. The ARP
	// identity captured here is the evidence a later uninstall needs to confirm
	// removal from a complete registry scan.
	if status == StatusInstalled && q.installedStore != nil {
		arpKeys := arpEvidenceKeys(task.Package)
		if err := q.installedStore.RecordInstalledWithEvidence(task.Package, productCode, arpKeys); err != nil {
			log.Printf("[WARN]: failed to record installed package %s: %v", task.Package.Name, err)
		}
	}

	q.mu.Lock()
	task.Status = status
	task.Output = output
	task.Error = errMsg
	task.FinishedAt = &finished
	taskCopy := *task
	q.mu.Unlock()

	q.stateMu.Unlock()

	// Report deployment result to OpenUEM via NATS
	if q.reporter != nil {
		action := openuem_nats.DeployAction{
			AgentId:        q.agentID,
			Action:         "install",
			PackageId:      taskCopy.Package.ID,
			PackageName:    taskCopy.Package.Name,
			PackageVersion: taskCopy.Package.Version,
			When:           finished,
			Failed:         status == StatusFailed,
			Info:           output,
		}
		if errMsg != "" {
			if action.Info != "" {
				action.Info += "\n"
			}
			action.Info += errMsg
		}

		if err := q.reporter.ReportDeployResult(action); err != nil {
			log.Printf("[ERROR]: could not report deploy result for task %s: %v", taskCopy.ID, err)
		}
	}
}
