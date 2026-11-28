package selfservice

import (
	"reflect"
	"testing"
)

func TestBuildWingetArgs(t *testing.T) {
	want := []string{
		"install",
		"--id", "VideoLAN.VLC",
		"--exact",
		"--scope", "machine",
		"--silent",
		"--accept-source-agreements",
		"--accept-package-agreements",
		"--override", "/S with spaces",
	}

	got := BuildWingetArgs("VideoLAN.VLC", `--override "/S with spaces"`)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BuildWingetArgs() = %#v, want %#v", got, want)
	}
}
