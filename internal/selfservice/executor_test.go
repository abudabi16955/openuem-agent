package selfservice

import (
	"reflect"
	"testing"
)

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
