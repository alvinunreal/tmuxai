package internal

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStartWaitIndicator_NonTTYPrintsStaticLine(t *testing.T) {
	orig := stdoutIsTerminal
	stdoutIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdoutIsTerminal = orig })

	out := captureStdout(t, func() {
		stop := startWaitIndicator("thinking")
		stop()
		stop()
	})

	if got, want := strings.TrimSpace(out), "thinking..."; got != want {
		t.Fatalf("non-TTY output = %q, want %q", got, want)
	}
}

func TestStartWaitIndicator_NonTTYLabelsAreDistinct(t *testing.T) {
	orig := stdoutIsTerminal
	stdoutIsTerminal = func() bool { return false }
	t.Cleanup(func() { stdoutIsTerminal = orig })

	out := captureStdout(t, func() {
		startWaitIndicator("thinking")()
		startWaitIndicator("summarizing")()
		startWaitIndicator("running tools")()
	})

	for _, label := range []string{"thinking...", "summarizing...", "running tools..."} {
		if !strings.Contains(out, label) {
			t.Errorf("expected %q in output %q", label, out)
		}
	}
}

func TestStartWaitIndicator_StopIsIdempotent(t *testing.T) {
	orig := stdoutIsTerminal
	stdoutIsTerminal = func() bool { return true }
	t.Cleanup(func() { stdoutIsTerminal = orig })

	captureStdout(t, func() {
		stop := startWaitIndicator("thinking")
		stop()
		stop()
	})
}

func TestStartWaitIndicator_TTYStopClearsWithoutPanic(t *testing.T) {
	orig := stdoutIsTerminal
	stdoutIsTerminal = func() bool { return true }
	t.Cleanup(func() { stdoutIsTerminal = orig })

	captureStdout(t, func() {
		stop := startWaitIndicator("summarizing")
		time.Sleep(20 * time.Millisecond)
		stop()
	})
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}

	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("close reader: %v", err)
	}
	return buf.String()
}
