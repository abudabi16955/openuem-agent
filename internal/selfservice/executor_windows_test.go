//go:build windows

package selfservice

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

func createUTF16Block(vars []string) []uint16 {
	var block []uint16
	for _, v := range vars {
		block = append(block, utf16.Encode([]rune(v))...)
		block = append(block, 0) // null-terminator for string
	}
	block = append(block, 0) // double null-terminator for block
	return block
}

func TestParseEnvBlock(t *testing.T) {
	tests := []struct {
		name     string
		input    []string
		expected []string
		isNil    bool
	}{
		{
			name:     "nil block",
			isNil:    true,
			expected: nil,
		},
		{
			name:     "empty block",
			input:    []string{},
			expected: nil,
		},
		{
			name:     "single variable",
			input:    []string{"VAR1=VALUE1"},
			expected: []string{"VAR1=VALUE1"},
		},
		{
			name: "multiple variables",
			input: []string{
				"ALLUSERSPROFILE=C:\\ProgramData",
				"APPDATA=C:\\Users\\User\\AppData\\Roaming",
				"HOMEPATH=\\Users\\User",
				"PATH=C:\\Windows;C:\\Windows\\System32",
				"USERNAME=User",
			},
			expected: []string{
				"ALLUSERSPROFILE=C:\\ProgramData",
				"APPDATA=C:\\Users\\User\\AppData\\Roaming",
				"HOMEPATH=\\Users\\User",
				"PATH=C:\\Windows;C:\\Windows\\System32",
				"USERNAME=User",
			},
		},
		{
			name: "variable with multiple equals signs and unicode",
			input: []string{
				"COMPLEX=a=b=c=d",
				"UNICODE_VAL=Zażółć gęślą jaźń",
			},
			expected: []string{
				"COMPLEX=a=b=c=d",
				"UNICODE_VAL=Zażółć gęślą jaźń",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.isNil {
				got := parseEnvBlock(nil)
				if got != nil {
					t.Fatalf("expected nil, got: %v", got)
				}
				return
			}

			raw := createUTF16Block(tc.input)
			var ptr *uint16
			if len(raw) > 0 {
				ptr = &raw[0]
			}

			got := parseEnvBlock(ptr)
			if len(tc.expected) == 0 {
				if len(got) != 0 {
					t.Fatalf("expected empty/nil, got: %v", got)
				}
				return
			}

			if !reflect.DeepEqual(got, tc.expected) {
				t.Fatalf("parseEnvBlock mismatch:\ngot:  %v\nwant: %v", got, tc.expected)
			}
		})
	}
}

func TestGrantUserReadAndExecute_SDDL(t *testing.T) {
	sddl := fmt.Sprintf("D:PAI(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;GRGX;;;%s)", "S-1-5-18")
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatalf("failed to parse SDDL: %v", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		t.Fatalf("failed to get DACL: %v", err)
	}
}

func TestWindowsExecutorUsesEXEPathAndSilentArgs(t *testing.T) {
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executor := NewWindowsExecutor(5 * time.Second)
	pkg := PackageItem{PackageType: "exe", ExecContext: "system",
		SilentArgs: `-test.run=^TestEXEInstallerFixture$ -- "C:\Program Files\Example"`}
	output, err := executor.Execute(pkg, path)
	if err != nil || !strings.Contains(output, "EXE installer fixture ran") {
		t.Fatalf("direct EXE execution failed: %q, %v", output, err)
	}

	for _, invalidPath := range []string{"", "setup.exe"} {
		if _, err := executor.Execute(pkg, invalidPath); err == nil {
			t.Errorf("accepted invalid installer path %q", invalidPath)
		}
	}
	pkg.ExecContext = "user"
	if _, err := executor.Execute(pkg, path); err == nil || !strings.Contains(err.Error(), "user token") {
		t.Fatalf("missing user token did not stop execution: %v", err)
	}
}

func TestEXEInstallerFixture(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	if os.Args[3] != `C:\Program Files\Example` {
		t.Fatalf("argument mismatch: %q", os.Args[3])
	}
	fmt.Println("EXE installer fixture ran")
}
