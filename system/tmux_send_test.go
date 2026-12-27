package system

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// fakeTmux puts a tmux script first in PATH that records its arguments, one
// call per line and separated by "|", and returns a function to read them.
func fakeTmux(t *testing.T) func() []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script")
	}

	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := "#!/bin/sh\nIFS='|'\nprintf '%s\\n' \"$*\" >> \"$TMUX_CALLS\"\n"
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_CALLS", log)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	return func() []string {
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	}
}

func TestTmuxSendCommandToPane(t *testing.T) {
	tests := []struct {
		name      string
		command   string
		autoenter bool
		want      []string
	}{
		{
			name:      "command with a key name as a word",
			command:   `echo Press Enter to continue`,
			autoenter: true,
			want: []string{
				"send-keys|-t|%1|-l|--|echo Press Enter to continue",
				"send-keys|-t|%1|Enter",
			},
		},
		{
			name:      "pasted lines keep their indentation",
			command:   "def upload():\n    # Home directory\n    return Download()",
			autoenter: true,
			want: []string{
				"send-keys|-t|%1|-l|--|def upload():",
				"send-keys|-t|%1|Enter",
				"send-keys|-t|%1|-l|--|    # Home directory",
				"send-keys|-t|%1|Enter",
				"send-keys|-t|%1|-l|--|    return Download()",
				"send-keys|-t|%1|Enter",
			},
		},
		{
			name:      "semicolon at the end of a line with a key name",
			command:   `cd Downloads;`,
			autoenter: true,
			want: []string{
				`send-keys|-t|%1|-l|--|cd Downloads\;`,
				"send-keys|-t|%1|Enter",
			},
		},
		{
			name:      "pasted list",
			command:   "- Home directory\n- other",
			autoenter: true,
			want: []string{
				"send-keys|-t|%1|-l|--|- Home directory",
				"send-keys|-t|%1|Enter",
				"send-keys|-t|%1|-l|--|- other",
				"send-keys|-t|%1|Enter",
			},
		},
		{
			name:    "keys",
			command: "C-a Escape",
			want:    []string{"send-keys|-t|%1|C-a|Escape"},
		},
		{
			name:    "text followed by a key",
			command: "vim example.txt Enter",
			want:    []string{"send-keys|-t|%1|vim example.txt|Enter"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := fakeTmux(t)
			if err := TmuxSendCommandToPane("%1", tt.command, tt.autoenter); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := calls(); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("unexpected tmux calls\nwant: %#v\n got: %#v", tt.want, got)
			}
		})
	}
}
