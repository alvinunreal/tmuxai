package internal

import (
	"slices"
	"strings"
)

const (
	// deltaContextLines is the number of trailing overlap lines kept before newly
	// appended lines so the model can see where the delta attaches.
	deltaContextLines = 2
	// deltaMaxRatio falls back to a full snapshot when a delta wouldn't save at
	// least 25% of the captured content bytes.
	deltaMaxRatio = 0.75
)

type paneCaptureState struct {
	Content     string
	AlternateOn bool
}

type paneContentMode int

const (
	paneContentFull paneContentMode = iota
	paneContentUnchanged
	paneContentCleared
	paneContentDelta
)

type paneContentRender struct {
	Mode    paneContentMode
	Content string
}

// computePaneContentDelta decides whether a pane capture can be sent as
// unchanged, cleared, an incremental sliding-window delta, or must be sent as
// a full snapshot (e.g. first capture, screen clear, alternate-screen TUI,
// >max_capture_lines of new output, or weak anchor).
func computePaneContentDelta(prev paneCaptureState, hasPrev bool, curr paneCaptureState) paneContentRender {
	if !hasPrev {
		return paneContentRender{Mode: paneContentFull, Content: curr.Content}
	}

	if curr.Content == prev.Content && curr.AlternateOn == prev.AlternateOn {
		return paneContentRender{Mode: paneContentUnchanged}
	}

	if curr.Content == "" && prev.Content != "" {
		return paneContentRender{Mode: paneContentCleared}
	}

	// Alternate-screen TUIs (vim, less, htop, ...) update in place rather than
	// appending to scrollback, so send a full snapshot whenever content changes.
	if curr.AlternateOn || prev.AlternateOn {
		return paneContentRender{Mode: paneContentFull, Content: curr.Content}
	}

	if prev.Content == "" {
		return paneContentRender{Mode: paneContentFull, Content: curr.Content}
	}

	prevLines := strings.Split(prev.Content, "\n")
	currLines := strings.Split(curr.Content, "\n")

	// Try matching against both the full previous capture (pure append) and
	// previous capture minus its last line (shell prompt line edited when a
	// command was typed onto it). Pick the longer safe overlap.
	bestOverlap := 0
	for tailTrim := 0; tailTrim <= 1; tailTrim++ {
		if len(prevLines) <= tailTrim {
			break
		}
		prevBase := prevLines[:len(prevLines)-tailTrim]
		overlap := findSuffixPrefixOverlap(prevBase, currLines)
		if overlap <= bestOverlap {
			continue
		}
		if !isSafeDeltaAnchor(currLines[:overlap], len(prevBase)) {
			continue
		}
		bestOverlap = overlap
	}

	if bestOverlap == 0 {
		return paneContentRender{Mode: paneContentFull, Content: curr.Content}
	}

	startIdx := bestOverlap - deltaContextLines
	if startIdx < 0 {
		startIdx = 0
	}
	deltaContent := strings.Join(currLines[startIdx:], "\n")
	if float64(len(deltaContent)) >= float64(len(curr.Content))*deltaMaxRatio {
		return paneContentRender{Mode: paneContentFull, Content: curr.Content}
	}

	return paneContentRender{Mode: paneContentDelta, Content: deltaContent}
}

// findSuffixPrefixOverlap returns the largest k (1 <= k < len(curr), k <= len(prev))
// such that prev[len(prev)-k:] equals curr[:k]. Requiring k < len(curr) guarantees
// there is at least one new line after the overlap.
func findSuffixPrefixOverlap(prev, curr []string) int {
	maxK := len(prev)
	if len(curr)-1 < maxK {
		maxK = len(curr) - 1
	}
	for k := maxK; k >= 1; k-- {
		if slices.Equal(prev[len(prev)-k:], curr[:k]) {
			return k
		}
	}
	return 0
}

// isSafeDeltaAnchor guards against false overlaps on blank lines or a single
// repeated short prompt line.
func isSafeDeltaAnchor(overlapLines []string, prevBaseLen int) bool {
	nonEmpty := 0
	trimmedChars := 0
	for _, line := range overlapLines {
		t := strings.TrimSpace(line)
		if t != "" {
			nonEmpty++
			trimmedChars += len(t)
		}
	}
	if len(overlapLines) >= 3 && nonEmpty >= 2 && trimmedChars >= 12 {
		return true
	}
	// Allow exact full-prefix matches on short initial captures.
	if prevBaseLen <= 4 && len(overlapLines) == prevBaseLen && nonEmpty >= 1 && trimmedChars >= 6 {
		return true
	}
	return false
}

// commitPaneCaptureState promotes the in-flight turn's pane snapshots once that
// turn's message has been appended to m.Messages.
func (m *Manager) commitPaneCaptureState() {
	if len(m.pendingPaneStates) == 0 {
		return
	}
	m.lastPaneStates = m.pendingPaneStates
	m.pendingPaneStates = nil
}

// resetPaneCaptureState clears tracked pane snapshots so the next turn sends
// fresh full captures (e.g. after /clear, /reset, /prepare, or /squash).
func (m *Manager) resetPaneCaptureState() {
	m.lastPaneStates = nil
	m.pendingPaneStates = nil
}
