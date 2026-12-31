package internal

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xo/rline"
)

type fakeTerminal struct {
	in   *io.PipeReader
	keys *io.PipeWriter
	mu   sync.Mutex
	out  bytes.Buffer
}

func newFakeTerminal() *fakeTerminal {
	in, keys := io.Pipe()
	return &fakeTerminal{in: in, keys: keys}
}

func (f *fakeTerminal) Read(p []byte) (int, error) {
	return f.in.Read(p)
}

func (f *fakeTerminal) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.Write(p)
}

func (f *fakeTerminal) Size() (int, int) {
	return 80, 24
}

func (f *fakeTerminal) SetRaw(bool) error {
	return nil
}

func (f *fakeTerminal) output() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.out.String()
}

func (f *fakeTerminal) close() {
	_ = f.keys.Close()
	_ = f.in.Close()
}

func writeEditorScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "editor.sh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func waitForOutput(t *testing.T, f *fakeTerminal, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(f.output(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("output never contained %q: %q", want, f.output())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReadlinePromptWrapsANSI(t *testing.T) {
	got := readlinePrompt("\x1b[32mTmuxAI\x1b[0m » ")
	want := "\x01\x1b[32m\x02TmuxAI\x01\x1b[0m\x02 » "
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCompletionFields(t *testing.T) {
	cases := []struct {
		in     string
		fields []string
		last   string
	}{
		{"", nil, ""},
		{"/co", []string{"/co"}, "/co"},
		{"/config ", []string{"/config", ""}, ""},
		{"/config set ", []string{"/config", "set", ""}, ""},
		{"/kb load ", []string{"/kb", "load", ""}, ""},
	}
	for _, tc := range cases {
		fields, last := completionFields(tc.in)
		if strings.Join(fields, "|") != strings.Join(tc.fields, "|") || last != tc.last {
			t.Errorf("completionFields(%q) = %v, %q; want %v, %q", tc.in, fields, last, tc.fields, tc.last)
		}
	}
}

func TestCompletionCandidates(t *testing.T) {
	cli := &CLIInterface{manager: &Manager{}}
	cases := []struct {
		in   string
		want []string
	}{
		{"/config ", []string{"set", "get"}},
		{"/yolo ", []string{"on", "off", "true", "false"}},
		{"/prepare ", []string{"bash", "zsh", "fish"}},
		{"/skill ", []string{"list", "load", "unload", "info", "validate"}},
	}
	for _, tc := range cases {
		fields, _ := completionFields(tc.in)
		got := cli.completionCandidates(fields)
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("candidates for %q = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestStartEditorUsesVisualAndArgs(t *testing.T) {
	script := writeEditorScript(t, `for last; do :; done
printf 'from visual args\n' > "$last"`)
	t.Setenv("VISUAL", script+" --wait")
	t.Setenv("EDITOR", "/bin/false")
	got, err := startEditor("original")
	if err != nil {
		t.Fatal(err)
	}
	if got != "from visual args" {
		t.Fatalf("got %q, want %q", got, "from visual args")
	}
}

func TestStartEditorFallsBackToEditor(t *testing.T) {
	script := writeEditorScript(t, `for last; do :; done
printf 'from editor\n' > "$last"`)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", script+" --flag")
	got, err := startEditor("original")
	if err != nil {
		t.Fatal(err)
	}
	if got != "from editor" {
		t.Fatalf("got %q, want %q", got, "from editor")
	}
}

func TestStartEditorPathWithSpaces(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My Editor")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "editor.sh")
	body := "#!/bin/sh\nfor last; do :; done\nprintf 'from spaced path\\n' > \"$last\"\n"
	if err := os.WriteFile(script, []byte(body), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", script)
	t.Setenv("EDITOR", "/bin/false")
	got, err := startEditor("original")
	if err != nil {
		t.Fatal(err)
	}
	if got != "from spaced path" {
		t.Fatalf("got %q, want %q", got, "from spaced path")
	}
}

func TestMigrateLegacyHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history")
	legacy := "first prompt\nliteral \\n prompt"
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if err := migrateLegacyHistory(path); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "first prompt\nliteral \\\\n prompt\n"
	if string(got) != want {
		t.Fatalf("got %q, want %q", string(got), want)
	}
	if err := migrateLegacyHistory(path); err != nil {
		t.Fatal(err)
	}
	again, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(again, got) {
		t.Fatalf("second migration changed history: %q -> %q", got, again)
	}
}

func TestEnsureUTF8Locale(t *testing.T) {
	cases := []struct {
		name    string
		lcAll   string
		lcCtype string
		lang    string
		want    string
	}{
		{"C locale", "C", "", "", "C.UTF-8"},
		{"bare LC_CTYPE", "", "UTF-8", "C", "C.UTF-8"},
		{"missing locale", "", "", "", "C.UTF-8"},
		{"UTF-8 locale", "en_US.UTF-8", "", "", "en_US.UTF-8"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LC_ALL", tc.lcAll)
			t.Setenv("LC_CTYPE", tc.lcCtype)
			t.Setenv("LANG", tc.lang)
			restore := ensureUTF8Locale()
			if got := os.Getenv("LC_ALL"); got != tc.want {
				t.Fatalf("LC_ALL = %q, want %q", got, tc.want)
			}
			restore()
			if got := os.Getenv("LC_ALL"); got != tc.lcAll {
				t.Fatalf("LC_ALL after restore = %q, want %q", got, tc.lcAll)
			}
		})
	}
}

func TestEditAndExecuteCommandReplacesLine(t *testing.T) {
	script := writeEditorScript(t, `for last; do :; done
printf 'edited line\n' > "$last"`)
	t.Setenv("VISUAL", script)

	f := newFakeTerminal()
	defer f.close()
	cli := &CLIInterface{manager: &Manager{}}
	session, err := rline.New(
		rline.WithTerminal(f),
		rline.WithPrompt("", ""),
		rline.WithCommand("edit-and-execute-command", rline.CommandFunc(cli.editAndExecuteCommand)),
		rline.WithInputrcLines([]string{`"\C-x\C-e": edit-and-execute-command`}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	done := make(chan string, 1)
	errs := make(chan error, 1)
	go func() {
		line, err := session.ReadLine("$ ")
		if err != nil {
			errs <- err
			return
		}
		done <- line
	}()

	if _, err := io.WriteString(f.keys, "hello\x18\x05"); err != nil {
		t.Fatal(err)
	}
	waitForOutput(t, f, "edited line")
	if _, err := io.WriteString(f.keys, "\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	case line := <-done:
		if line != "edited line" {
			t.Fatalf("got %q, want %q", line, "edited line")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLine did not return")
	}
}

func TestCompletionInsideWord(t *testing.T) {
	f := newFakeTerminal()
	defer f.close()
	cli := &CLIInterface{manager: &Manager{}}
	session, err := rline.New(
		rline.WithTerminal(f),
		rline.WithPrompt("", ""),
		rline.WithCompleter(rline.CompleterFunc(cli.complete)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	done := make(chan string, 1)
	errs := make(chan error, 1)
	go func() {
		line, err := session.ReadLine("$ ")
		if err != nil {
			errs <- err
			return
		}
		done <- line
	}()
	if _, err := io.WriteString(f.keys, "/config set\x1b[D\t\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	case line := <-done:
		if line != "/config set " {
			t.Fatalf("got %q, want %q", line, "/config set ")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLine did not return")
	}
}

func TestCompletionInSession(t *testing.T) {
	f := newFakeTerminal()
	defer f.close()
	cli := &CLIInterface{manager: &Manager{}}
	session, err := rline.New(
		rline.WithTerminal(f),
		rline.WithPrompt("", ""),
		rline.WithCompleter(rline.CompleterFunc(cli.complete)),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = session.Close() }()

	done := make(chan string, 1)
	errs := make(chan error, 1)
	go func() {
		line, err := session.ReadLine("$ ")
		if err != nil {
			errs <- err
			return
		}
		done <- line
	}()
	if _, err := io.WriteString(f.keys, "/config s\t\r"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		t.Fatal(err)
	case line := <-done:
		if line != "/config set " {
			t.Fatalf("got %q, want %q", line, "/config set ")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLine did not return")
	}
}
