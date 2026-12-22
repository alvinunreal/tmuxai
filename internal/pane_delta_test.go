package internal

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alvinunreal/tmuxai/config"
	"github.com/alvinunreal/tmuxai/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func numberedLines(start, end int) string {
	lines := make([]string, 0, end-start+1)
	for i := start; i <= end; i++ {
		lines = append(lines, fmt.Sprintf("output line %03d: payload", i))
	}
	return strings.Join(lines, "\n")
}

func TestComputePaneContentDelta(t *testing.T) {
	t.Run("first capture sends full snapshot", func(t *testing.T) {
		curr := paneCaptureState{Content: numberedLines(1, 20)}
		got := computePaneContentDelta(paneCaptureState{}, false, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("identical capture sends unchanged", func(t *testing.T) {
		state := paneCaptureState{Content: numberedLines(1, 20)}
		got := computePaneContentDelta(state, true, state)
		assert.Equal(t, paneContentUnchanged, got.Mode)
		assert.Empty(t, got.Content)
	})

	t.Run("pane cleared to empty sends cleared", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 10)}
		curr := paneCaptureState{Content: ""}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentCleared, got.Mode)
		assert.Empty(t, got.Content)
	})

	t.Run("empty pane gaining content sends full snapshot", func(t *testing.T) {
		prev := paneCaptureState{Content: ""}
		curr := paneCaptureState{Content: numberedLines(1, 5)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("pure tail append sends delta with two anchor lines", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 20)}
		curr := paneCaptureState{Content: numberedLines(1, 22)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentDelta, got.Mode)
		assert.Equal(t, numberedLines(19, 22), got.Content)
	})

	t.Run("sliding window rollover sends only new lines plus anchor", func(t *testing.T) {
		// Simulates capture-pane -S -200 where 5 lines scrolled off the top
		// and 5 new lines appeared at the bottom.
		prev := paneCaptureState{Content: numberedLines(1, 200)}
		curr := paneCaptureState{Content: numberedLines(6, 205)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentDelta, got.Mode)
		assert.Equal(t, numberedLines(199, 205), got.Content)
	})

	t.Run("shell prompt line edited with command sends delta including typed command", func(t *testing.T) {
		prev := paneCaptureState{
			Content: numberedLines(1, 25) + "\nalvin@mac:~/repo $",
		}
		curr := paneCaptureState{
			Content: numberedLines(3, 25) + "\nalvin@mac:~/repo $ ls -la\ntotal 16\nREADME.md\nalvin@mac:~/repo $",
		}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentDelta, got.Mode)
		expected := numberedLines(24, 25) + "\nalvin@mac:~/repo $ ls -la\ntotal 16\nREADME.md\nalvin@mac:~/repo $"
		assert.Equal(t, expected, got.Content)
	})

	t.Run("screen clear followed by new output falls back to full", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 50)}
		curr := paneCaptureState{Content: "alvin@mac:~/repo $ clear\nalvin@mac:~/repo $ uname -a\nDarwin arm64"}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("large output replacing entire window falls back to full", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 200)}
		curr := paneCaptureState{Content: numberedLines(250, 449)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("alternate screen TUI unchanged still deduplicates", func(t *testing.T) {
		state := paneCaptureState{Content: "VIM - Vi IMproved\nline 1\nline 2", AlternateOn: true}
		got := computePaneContentDelta(state, true, state)
		assert.Equal(t, paneContentUnchanged, got.Mode)
	})

	t.Run("alternate screen TUI edit always sends full snapshot", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 30), AlternateOn: true}
		curr := paneCaptureState{Content: numberedLines(1, 31), AlternateOn: true}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("entering or leaving alternate screen sends full snapshot", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 30), AlternateOn: false}
		curr := paneCaptureState{Content: numberedLines(1, 30), AlternateOn: true}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)

		back := computePaneContentDelta(curr, true, prev)
		assert.Equal(t, paneContentFull, back.Mode)
	})

	t.Run("weak anchor of blank or trivial lines falls back to full", func(t *testing.T) {
		prev := paneCaptureState{Content: "alpha\nbeta\ngamma\n\n\n$"}
		curr := paneCaptureState{Content: "\n\n$\ncompletely different screen\nmore lines\nend"}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("large delta above size ratio threshold falls back to full", func(t *testing.T) {
		// Only 3 shared lines followed by 30 new lines (>75% of full capture).
		prev := paneCaptureState{Content: numberedLines(1, 20)}
		curr := paneCaptureState{Content: numberedLines(18, 50)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})

	t.Run("shrinking pane without append falls back to full", func(t *testing.T) {
		prev := paneCaptureState{Content: numberedLines(1, 20)}
		curr := paneCaptureState{Content: numberedLines(1, 15)}
		got := computePaneContentDelta(prev, true, curr)
		assert.Equal(t, paneContentFull, got.Mode)
		assert.Equal(t, curr.Content, got.Content)
	})
}

func TestGetTmuxPanesInXml_DeltaLifecycle(t *testing.T) {
	originalWindowTarget := system.TmuxCurrentWindowTarget
	originalCurrentPaneID := system.TmuxCurrentPaneId
	originalPanesDetails := system.TmuxPanesDetails
	originalCapturePane := system.TmuxCapturePane
	t.Cleanup(func() {
		system.TmuxCurrentWindowTarget = originalWindowTarget
		system.TmuxCurrentPaneId = originalCurrentPaneID
		system.TmuxPanesDetails = originalPanesDetails
		system.TmuxCapturePane = originalCapturePane
	})

	system.TmuxCurrentWindowTarget = func() (string, error) { return "@1:1", nil }
	system.TmuxCurrentPaneId = func() (string, error) { return "%1", nil }
	system.TmuxPanesDetails = func(target string) ([]system.TmuxPaneDetails, error) {
		return []system.TmuxPaneDetails{
			{Id: "%1", CurrentCommand: "tmuxai"},
			{Id: "%2", CurrentCommand: "zsh"},
			{Id: "%3", CurrentCommand: "tail"},
		}, nil
	}

	paneContents := map[string]string{
		"%2": numberedLines(1, 25) + "\nalvin@mac $",
		"%3": numberedLines(100, 120),
	}
	system.TmuxCapturePane = func(paneId string, maxLines int) (string, error) {
		return paneContents[paneId], nil
	}

	m := &Manager{
		Config:            &config.Config{MaxCaptureLines: 200},
		PaneId:            "%1",
		ExecPane:          &system.TmuxPaneDetails{Id: "%2"},
		OS:                "darwin",
		SessionOverrides:  map[string]interface{}{},
		ForcedReadPaneIDs: map[string]bool{},
		Messages:          []ChatMessage{},
	}

	// Turn 1: first capture sends full content for both panes.
	xml1 := m.getTmuxPanesInXmlFn(m.Config)
	assert.Contains(t, xml1, "<pane_content>\n"+paneContents["%2"]+"\n</pane_content>")
	assert.Contains(t, xml1, "<pane_content>\n"+paneContents["%3"]+"\n</pane_content>")

	// Simulate an aborted/uncommitted turn (not appended to m.Messages):
	// Turn 1b must still send full content because Turn 1 was not committed.
	xml1b := m.getTmuxPanesInXmlFn(m.Config)
	assert.Contains(t, xml1b, "<pane_content>\n"+paneContents["%2"]+"\n</pane_content>")
	assert.NotContains(t, xml1b, `unchanged="true"`)

	// Commit Turn 1b into history.
	m.Messages = append(m.Messages, ChatMessage{Content: xml1b, FromUser: true})
	m.commitPaneCaptureState()

	// Turn 2: exec pane runs a command; read-only pane is unchanged.
	paneContents["%2"] = numberedLines(3, 25) + "\nalvin@mac $ pwd\n/tmp\nalvin@mac $"
	xml2 := m.getTmuxPanesInXmlFn(m.Config)
	assert.Contains(t, xml2, "<pane_content mode=\"delta\">\n"+numberedLines(24, 25)+"\nalvin@mac $ pwd\n/tmp\nalvin@mac $\n</pane_content>")
	assert.NotContains(t, xml2, "output line 003: payload")
	assert.Contains(t, xml2, `<pane_content unchanged="true" />`)

	m.Messages = append(m.Messages, ChatMessage{Content: xml2, FromUser: true})
	m.commitPaneCaptureState()

	// Turn 3: read-only pane cleared to empty.
	paneContents["%3"] = ""
	xml3 := m.getTmuxPanesInXmlFn(m.Config)
	assert.Contains(t, xml3, `<pane_content cleared="true" />`)
	assert.Contains(t, xml3, `<pane_content unchanged="true" />`)

	m.Messages = append(m.Messages, ChatMessage{Content: xml3, FromUser: true})
	m.commitPaneCaptureState()

	// After /clear or /squash (resetPaneCaptureState), next turn sends full snapshot again.
	m.Messages = []ChatMessage{{Content: "CHAT HISTORY SUMMARY: ...", FromUser: false}}
	m.resetPaneCaptureState()
	paneContents["%3"] = numberedLines(200, 210)
	xml4 := m.getTmuxPanesInXmlFn(m.Config)
	require.Contains(t, xml4, "<pane_content>\n"+paneContents["%2"]+"\n</pane_content>")
	require.Contains(t, xml4, "<pane_content>\n"+paneContents["%3"]+"\n</pane_content>")
	assert.NotContains(t, xml4, `unchanged="true"`)
	assert.NotContains(t, xml4, `mode="delta"`)
}
