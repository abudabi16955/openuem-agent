package selfservice

import (
	"fmt"
	"reflect"
	"testing"
)

func TestExitCodeFromErrorAndRestartRequired(t *testing.T) {
	if got := exitCodeFromError(&commandExitError{Code: 3010}); got != 3010 {
		t.Fatalf("exitCodeFromError = %d, want 3010", got)
	}
	if !isRestartRequiredExitCode(3010) {
		t.Fatalf("exit code 3010 must be treated as restart required")
	}
	for _, code := range []int{0, 1, 1603, 1618} {
		if isRestartRequiredExitCode(code) {
			t.Fatalf("exit code %d must not be treated as restart required", code)
		}
	}
	if got := exitCodeFromError(fmt.Errorf("plain error")); got != -1 {
		t.Fatalf("exitCodeFromError(plain) = %d, want -1", got)
	}
}

func TestBuildWingetArgs(t *testing.T) {
	baseArgs := []string{
		"install",
		"--id", "VideoLAN.VLC",
		"--exact",
		"--scope", "machine",
		"--silent",
		"--accept-source-agreements",
		"--accept-package-agreements",
	}

	tests := []struct {
		name       string
		customArgs string
		want       []string
	}{
		{
			name: "default source without custom arguments",
			want: append(append([]string{}, baseArgs...),
				"--source", "winget"),
		},
		{
			name:       "default source with other custom arguments",
			customArgs: `--override "/S with spaces"`,
			want: append(append([]string{}, baseArgs...),
				"--source", "winget", "--override", "/S with spaces"),
		},
		{
			name:       "custom long source",
			customArgs: "--source msstore --disable-interactivity",
			want: append(append([]string{}, baseArgs...),
				"--source", "msstore", "--disable-interactivity"),
		},
		{
			name:       "custom short source",
			customArgs: "-s msstore --disable-interactivity",
			want: append(append([]string{}, baseArgs...),
				"-s", "msstore", "--disable-interactivity"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := BuildWingetArgs("VideoLAN.VLC", tt.customArgs)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("BuildWingetArgs() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestWingetTargetID(t *testing.T) {
	tests := []struct {
		name string
		pkg  PackageItem
		want string
	}{
		{
			name: "source URL has highest priority",
			pkg: PackageItem{
				Name:        "7-Zip",
				SourceURL:   "7zip.7zip",
				DownloadURL: "legacy.package.id",
			},
			want: "7zip.7zip",
		},
		{
			name: "legacy download URL package ID is supported",
			pkg: PackageItem{
				Name:        "VLC media player",
				DownloadURL: "VideoLAN.VLC",
			},
			want: "VideoLAN.VLC",
		},
		{
			name: "API download path is never used as package ID",
			pkg: PackageItem{
				Name:        "Mozilla.Firefox",
				DownloadURL: "/api/v1/packages/download/7af3d4d8",
			},
			want: "Mozilla.Firefox",
		},
		{
			name: "name is fallback when identifiers are empty",
			pkg:  PackageItem{Name: "Git.Git"},
			want: "Git.Git",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := wingetTargetID(tt.pkg); got != tt.want {
				t.Fatalf("wingetTargetID() = %q, want %q", got, tt.want)
			}
		})
	}
}
