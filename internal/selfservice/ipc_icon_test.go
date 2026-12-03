package selfservice

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestQueue(t *testing.T) *InstallationQueue {
	t.Helper()
	q := NewInstallationQueue(nil, &mockExecutor{}, &mockReporter{}, "agent-test", "")
	t.Cleanup(q.Stop)
	return q
}

func TestIPCDispatcher_CatalogStripsIcons(t *testing.T) {
	cm, err := NewCatalogManager(t.TempDir())
	require.NoError(t, err)

	bigIcon := "data:image/png;base64," + strings.Repeat("A", 2<<20)
	require.NoError(t, cm.UpdatePackages([]PackageItem{
		{ID: "pkg-with-icon", Name: "With Icon", PackageType: "msi", Enabled: true, IconURL: bigIcon},
		{ID: "pkg-no-icon", Name: "No Icon", PackageType: "msi", Enabled: true},
	}))

	dispatcher := NewIPCDispatcher(cm, newTestQueue(t))

	resp := dispatcher.Dispatch(IPCRequest{Action: "get_catalog"})
	require.True(t, resp.Success)
	require.NotNil(t, resp.Catalog)
	require.Len(t, resp.Catalog.Packages, 2)

	for _, p := range resp.Catalog.Packages {
		assert.Empty(t, p.IconURL, "catalog payload must not carry icon bytes")
	}
	assert.True(t, resp.Catalog.Packages[0].HasIcon)
	assert.False(t, resp.Catalog.Packages[1].HasIcon)

	icon := dispatcher.Dispatch(IPCRequest{Action: "get_icon", PackageID: "pkg-with-icon"})
	require.True(t, icon.Success)
	assert.Equal(t, bigIcon, icon.IconURL)

	unknown := dispatcher.Dispatch(IPCRequest{Action: "get_icon", PackageID: "missing"})
	assert.False(t, unknown.Success)
}

func TestIPCServer_LargeIconRoundTrip(t *testing.T) {
	var pipePath string
	if runtime.GOOS == "windows" {
		pipePath = fmt.Sprintf(`\\.\pipe\OpenUEM_Test_%d`, time.Now().UnixNano())
	} else {
		pipePath = filepath.Join(t.TempDir(), "large-icon.sock")
	}

	cm, err := NewCatalogManager(t.TempDir())
	require.NoError(t, err)

	bigIcon := "data:image/png;base64," + strings.Repeat("A", 2<<20)
	require.NoError(t, cm.UpdatePackages([]PackageItem{
		{ID: "pkg-large-icon", Name: "Large Icon", PackageType: "msi", Enabled: true, IconURL: bigIcon},
	}))

	dispatcher := NewIPCDispatcher(cm, newTestQueue(t))
	server := NewIPCServer(pipePath, dispatcher)
	require.NoError(t, server.Start())
	defer server.Stop()

	time.Sleep(50 * time.Millisecond)

	// Catalog response stays small and advertises the icon without embedding it.
	catalogResp, err := CallIPC(pipePath, IPCRequest{Action: "get_catalog"})
	require.NoError(t, err)
	require.True(t, catalogResp.Success)
	require.Len(t, catalogResp.Catalog.Packages, 1)
	assert.True(t, catalogResp.Catalog.Packages[0].HasIcon)
	assert.Empty(t, catalogResp.Catalog.Packages[0].IconURL)

	// A >1 MiB icon must survive a real IPC round trip (framed, not 64 KiB).
	iconResp, err := CallIPC(pipePath, IPCRequest{Action: "get_icon", PackageID: "pkg-large-icon"})
	require.NoError(t, err, "a >1 MiB icon must not fail with ERROR_MORE_DATA")
	require.True(t, iconResp.Success)
	assert.Equal(t, bigIcon, iconResp.IconURL)
}
