package selfservice

import (
	"encoding/json"
	"fmt"
	"log"
)

// DefaultNamedPipeName is the primary Windows Named Pipe for OpenUEM Self-Service Portal IPC.
const DefaultNamedPipeName = `\\.\pipe\OpenUEM_SelfService_IPC`

// LegacyNamedPipeName is the legacy Windows Named Pipe kept for backwards compatibility.
const LegacyNamedPipeName = `\\.\pipe\openuem-selfservice`

// IPCRequest represents a request sent across the named pipe.
type IPCRequest struct {
	Action    string `json:"action"` // "get_catalog", "install", "get_status"
	PackageID string `json:"package_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
}

// IPCResponse represents the response returned across the named pipe.
type IPCResponse struct {
	Success bool               `json:"success"`
	Error   string             `json:"error,omitempty"`
	Catalog *Catalog           `json:"catalog,omitempty"`
	Task    *InstallationTask  `json:"task,omitempty"`
	Tasks   []InstallationTask `json:"tasks"`
	Status  JobStatus          `json:"status,omitempty"`
	IconURL string             `json:"icon_url,omitempty"`
}

// IPCDispatcher handles and validates incoming IPC requests.
type IPCDispatcher struct {
	catalogMgr     *CatalogManager
	queue          *InstallationQueue
	installedStore *InstalledStore
	syncFunc       func() error
}

// SetSyncFunc sets a callback to execute when a sync action is requested via IPC.
func (d *IPCDispatcher) SetSyncFunc(fn func() error) {
	d.syncFunc = fn
}

// NewIPCDispatcher creates a new IPC dispatcher.
func NewIPCDispatcher(catalogMgr *CatalogManager, queue *InstallationQueue, store ...*InstalledStore) *IPCDispatcher {
	var s *InstalledStore
	if len(store) > 0 {
		s = store[0]
	}

	return &IPCDispatcher{
		catalogMgr:     catalogMgr,
		queue:          queue,
		installedStore: s,
	}
}

// HandleMessage parses and executes an IPC request, producing an IPCResponse.
func (d *IPCDispatcher) HandleMessage(msg []byte, userTokens ...uintptr) []byte {
	var userToken uintptr
	if len(userTokens) > 0 {
		userToken = userTokens[0]
	}

	var req IPCRequest
	if err := json.Unmarshal(msg, &req); err != nil {
		closeToken(userToken)
		return d.errorResponse(fmt.Sprintf("invalid IPC request json: %v", err))
	}

	resp := d.Dispatch(req, userToken)
	data, err := json.Marshal(resp)
	if err != nil {
		return d.errorResponse(fmt.Sprintf("failed to marshal IPC response: %v", err))
	}
	return data
}

// Dispatch executes the request with strict validation.
func (d *IPCDispatcher) Dispatch(req IPCRequest, userTokens ...uintptr) IPCResponse {
	var userToken uintptr
	if len(userTokens) > 0 {
		userToken = userTokens[0]
	}

	switch req.Action {
	case "get_catalog":
		closeToken(userToken)
		d.reconcileInstalled()
		cat := d.catalogMgr.GetCatalog()
		for i := range cat.Packages {
			cat.Packages[i].InstalledVersion = DetectInstalledVersion(cat.Packages[i], d.installedStore)
			stripIcon(&cat.Packages[i])
		}
		return IPCResponse{
			Success: true,
			Catalog: &cat,
		}

	case "sync":
		closeToken(userToken)
		if d.syncFunc != nil {
			if err := d.syncFunc(); err != nil {
				log.Printf("[WARN]: IPC catalog sync failed: %v", err)
			}
		}
		d.reconcileInstalled()
		cat := d.catalogMgr.GetCatalog()
		for i := range cat.Packages {
			cat.Packages[i].InstalledVersion = DetectInstalledVersion(cat.Packages[i], d.installedStore)
			stripIcon(&cat.Packages[i])
		}
		return IPCResponse{
			Success: true,
			Catalog: &cat,
		}

	case "get_icon":
		// Icons are intentionally excluded from the catalog payload because a
		// single base64 icon can exceed the IPC frame. The portal fetches them
		// lazily, one package at a time, through this action.
		closeToken(userToken)
		if req.PackageID == "" {
			return IPCResponse{Success: false, Error: "package_id is required"}
		}
		pkg, found := d.catalogMgr.FindPackage(req.PackageID)
		if !found {
			return IPCResponse{Success: false, Error: fmt.Sprintf("package %s is not found in authorized catalog", req.PackageID)}
		}
		return IPCResponse{Success: true, IconURL: pkg.IconURL}

	case "install":
		// CRITICAL SECURITY ENFORCEMENT:
		// Installation accepts EXCLUSIVELY ActionID/UUID present in authorized catalog.json.
		// Arbitrary paths and command injection from unprivileged users are strictly disallowed.
		if req.PackageID == "" {
			closeToken(userToken)
			return IPCResponse{Success: false, Error: "package_id is required"}
		}

		pkg, found := d.catalogMgr.FindPackage(req.PackageID)
		if !found {
			closeToken(userToken)
			return IPCResponse{
				Success: false,
				Error:   fmt.Sprintf("package %s is not found in authorized catalog", req.PackageID),
			}
		}

		if !pkg.Enabled {
			closeToken(userToken)
			return IPCResponse{
				Success: false,
				Error:   fmt.Sprintf("package %s is disabled in catalog", pkg.Name),
			}
		}

		// S-16: Enqueue passes the userToken directly to the created task.
		// Ownership of userToken is transferred to Enqueue, which closes it on failure or task completion.
		task, err := d.queue.Enqueue(*pkg, userToken)
		if err != nil {
			return IPCResponse{
				Success: false,
				Error:   err.Error(),
			}
		}

		return IPCResponse{
			Success: true,
			Task:    task,
		}

	case "get_status":
		closeToken(userToken)
		if req.TaskID != "" {
			task, found := d.queue.GetTask(req.TaskID)
			if !found {
				return IPCResponse{Success: false, Error: "task not found"}
			}
			return IPCResponse{Success: true, Task: task}
		}

		if req.PackageID != "" {
			st := d.queue.GetStatusByPackageID(req.PackageID)
			return IPCResponse{Success: true, Status: st}
		}

		// Always return a JSON array so clients can treat an empty queue as a
		// regular state instead of guessing whether `tasks` is missing.
		tasks := d.queue.GetAllTasks()
		if tasks == nil {
			tasks = []InstallationTask{}
		}
		return IPCResponse{Success: true, Tasks: tasks}

	default:
		closeToken(userToken)
		log.Printf("[WARN]: unknown IPC action requested: %s", req.Action)
		return IPCResponse{
			Success: false,
			Error:   fmt.Sprintf("unknown action: %s", req.Action),
		}
	}
}

// stripIcon reports whether a package has an icon and removes the heavy icon
// payload from the catalog response. Icons are served separately via get_icon.
func stripIcon(p *PackageItem) {
	p.HasIcon = p.IconURL != ""
	p.IconURL = ""
}

// reconcileInstalled prunes installed records whose MSI product is no longer
// present in the Windows uninstall registry before the catalog is rendered, so
// the portal reports the real endpoint state instead of a stale entry.
func (d *IPCDispatcher) reconcileInstalled() {
	if d.installedStore == nil {
		return
	}
	if err := d.installedStore.ReconcileInstalled(); err != nil {
		log.Printf("[WARN]: could not reconcile installed packages with the registry: %v", err)
	}
}

func (d *IPCDispatcher) errorResponse(err string) []byte {
	resp := IPCResponse{Success: false, Error: err}
	data, _ := json.Marshal(resp)
	return data
}
