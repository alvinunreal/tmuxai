package internal

import (
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/briandowns/spinner"
	"golang.org/x/term"
)

// waitSpinnerCharset is a constant-width braille set so the wait line does not
// grow and shrink in a narrow pane.
var waitSpinnerCharset = spinner.CharSets[14]

// stdoutIsTerminal reports whether wait indicators can animate in place.
// Tests override this to exercise the TTY and non-TTY paths.
var stdoutIsTerminal = func() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// startWaitIndicator shows a one-line wait state labeled with the current
// activity (thinking, summarizing, running tools, ...). On a TTY it animates a
// constant-width braille spinner and live elapsed seconds. Off a TTY it prints
// one static line. The returned stop func is idempotent and clears the line.
func startWaitIndicator(label string) func() {
	if !stdoutIsTerminal() {
		fmt.Println(label + "...")
		return func() {}
	}

	s := spinner.New(waitSpinnerCharset, 100*time.Millisecond, spinner.WithWriterFile(os.Stdout))
	start := time.Now()
	setElapsed := func() {
		s.Lock()
		s.Suffix = fmt.Sprintf(" %s (%ds)", label, int(time.Since(start).Seconds()))
		s.Unlock()
	}
	setElapsed()
	s.Start()

	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				setElapsed()
			}
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(done)
			s.Stop()
		})
	}
}
