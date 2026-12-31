package internal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/alvinunreal/tmuxai/config"
	"github.com/xo/rline"
)

// Message represents a chat message
type ChatMessage struct {
	Content   string
	FromUser  bool
	Timestamp time.Time
}

type CLIInterface struct {
	manager     *Manager
	initMessage string
}

func NewCLIInterface(manager *Manager) *CLIInterface {
	return &CLIInterface{
		manager:     manager,
		initMessage: "",
	}
}

var ansiPromptRE = regexp.MustCompile("\x1b\\[[0-9;:?]*[ -/]*[@-~]")

func readlinePrompt(prompt string) string {
	return ansiPromptRE.ReplaceAllStringFunc(prompt, func(seq string) string {
		return "\x01" + seq + "\x02"
	})
}

func isUTF8Locale(loc string) bool {
	if strings.EqualFold(loc, "UTF-8") || strings.EqualFold(loc, "utf8") {
		return false
	}
	lower := strings.ToLower(loc)
	return strings.Contains(lower, "utf-8") || strings.Contains(lower, "utf8")
}

// rline reads the locale once, when it opens the session. A C locale or bare
// UTF-8 makes it treat non-ASCII input as Meta keys.
func ensureUTF8Locale() func() {
	loc := ""
	for _, name := range []string{"LC_ALL", "LC_CTYPE", "LANG"} {
		if value := os.Getenv(name); value != "" {
			loc = value
			break
		}
	}
	if isUTF8Locale(loc) {
		return func() {}
	}
	old, ok := os.LookupEnv("LC_ALL")
	_ = os.Setenv("LC_ALL", "C.UTF-8")
	return func() {
		if ok {
			_ = os.Setenv("LC_ALL", old)
		} else {
			_ = os.Unsetenv("LC_ALL")
		}
	}
}

func newRlineSession(options ...rline.Option) (*rline.Prompt, error) {
	restoreLocale := ensureUTF8Locale()
	defer restoreLocale()
	return rline.New(options...)
}

func migrateLegacyHistory(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(data) == 0 || data[len(data)-1] == '\n' {
		return nil
	}
	var out bytes.Buffer
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		for _, ch := range line {
			switch {
			case ch == '\\':
				out.WriteString(`\\`)
			case ch == '\r':
			case ch == '\t':
				out.WriteString(`\t`)
			case ch < ' ' || ch > '~' || ch == '#':
				fmt.Fprintf(&out, `\x%02X`, ch)
			default:
				out.WriteByte(ch)
			}
		}
		out.WriteByte('\n')
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".history-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(info.Mode().Perm()); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(out.Bytes()); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// Start starts the CLI interface
func (c *CLIInterface) Start(initMessage string) error {
	c.printWelcomeMessage()

	historyPath := config.GetConfigFilePath("history")
	if err := migrateLegacyHistory(historyPath); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: cannot migrate history: %v\n", err)
	}
	session, err := newRlineSession(
		rline.WithPrompt("", ""),
		rline.WithHistoryFile(historyPath),
		rline.WithHistoryLimit(rline.NoHistoryLimit),
		rline.WithCompleter(rline.CompleterFunc(c.complete)),
		rline.WithUserInputrc(true),
		rline.WithAppName("tmuxai"),
		rline.WithCommand("edit-and-execute-command", rline.CommandFunc(c.editAndExecuteCommand)),
	)
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()

	if initMessage != "" {
		fmt.Printf("%s%s\n", c.manager.GetPrompt(), initMessage)
		c.processInput(initMessage)
	}

	for {
		line, err := session.ReadLine(readlinePrompt(c.manager.GetPrompt()))

		if errors.Is(err, rline.ErrInterrupted) {
			// Ctrl+C pressed, clear the line and continue
			continue
		} else if errors.Is(err, io.EOF) {
			// Ctrl+D pressed, exit
			return nil
		} else if err != nil {
			return err
		}

		// Process the input (preserving multiline content)
		input := line // Keep the original line including newlines

		// Check for exit/quit commands (only if it's the entire line content)
		trimmed := strings.TrimSpace(input)
		if trimmed == "exit" || trimmed == "quit" || strings.EqualFold(trimmed, "/exit") {
			return nil
		}
		if trimmed == "" {
			continue
		}

		c.processInput(input)
	}
}

// printWelcomeMessage prints a welcome message
func (c *CLIInterface) printWelcomeMessage() {
	fmt.Println()
	fmt.Println("Type '/help' for a list of commands, '/exit' to quit")
	fmt.Println()
}

func editorSpec() (string, error) {
	for _, key := range []string{"VISUAL", "EDITOR"} {
		if value := strings.TrimSpace(os.Getenv(key)); value != "" {
			return value, nil
		}
	}
	for _, name := range []string{"vim", "vi", "nano", "emacs"} {
		if _, err := exec.LookPath(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("no editor found; set $VISUAL or $EDITOR")
}

// startEditor opens the given text in an external editor and returns the edited result
func startEditor(source string) (string, error) {
	spec, err := editorSpec()
	if err != nil {
		return source, err
	}

	fd, err := os.CreateTemp("", "tmuxai-prompt-*.txt")
	if err != nil {
		return source, err
	}
	fname := fd.Name()
	defer func() { _ = os.Remove(fname) }()

	if _, err := io.WriteString(fd, source); err != nil {
		_ = fd.Close()
		return source, err
	}
	if err := fd.Close(); err != nil {
		return source, err
	}

	// Run a literal executable directly so paths with spaces work.
	var cmd *exec.Cmd
	if path, err := exec.LookPath(spec); err == nil {
		cmd = exec.Command(path, fname)
	} else {
		cmd = exec.Command("sh", "-c", spec+` "$1"`, "sh", fname)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return source, err
	}

	update, err := os.ReadFile(fname)
	if err != nil {
		return source, err
	}
	update = bytes.TrimSuffix(update, []byte{'\n'})
	update = bytes.TrimSuffix(update, []byte{'\r'})
	return string(update), nil
}

// editAndExecuteCommand opens the current buffer in an external editor
func (c *CLIInterface) editAndExecuteCommand(l *rline.Line) {
	source := l.Text()
	edited := source
	err := l.Release(func(io.ReadWriter) error {
		var err error
		edited, err = startEditor(source)
		return err
	})
	if err != nil {
		l.Print(fmt.Sprintf("Editor error: %v\n", err))
		return
	}
	l.Replace(edited, len(edited))
}

func (c *CLIInterface) processInput(input string) {
	if c.manager.IsMessageSubcommand(input) {
		c.manager.ProcessSubCommand(input)
		return
	}

	// Set up signal handling for Ctrl+C
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt)

	// Set up a notification channel
	done := make(chan struct{})

	// Create a cancellable context
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Launch a goroutine just for handling the interrupt
	go func() {
		select {
		case <-sigChan:
			cancel()
			c.manager.Status = ""
			c.manager.WatchMode = false
		case <-done:
		}
	}()

	// Run the message processing in the main thread
	c.manager.Status = "running"
	c.manager.ProcessUserMessage(ctx, input)
	c.manager.Status = ""

	close(done)

	signal.Stop(sigChan)
}

func completionFields(before string) ([]string, string) {
	if before == "" {
		return nil, ""
	}
	fields := strings.Fields(before)
	if len(fields) == 0 {
		return []string{""}, ""
	}
	last := before[len(before)-1]
	if strings.ContainsRune(" \t\r\n\v\f", rune(last)) {
		return append(fields, ""), ""
	}
	return fields, fields[len(fields)-1]
}

func (c *CLIInterface) complete(cmp *rline.Completion, _ string) {
	line := cmp.Text()
	cursor := cmp.Cursor()
	if cursor < 0 {
		cursor = 0
	}
	if cursor > len(line) {
		cursor = len(line)
	}
	fields, lastWord := completionFields(line[:cursor])
	candidates := c.completionCandidates(fields)
	if len(candidates) == 0 {
		return
	}
	cmp.KeepOrder()
	needle := strings.ToLower(lastWord)
	deleteAfter := 0
	for cursor+deleteAfter < len(line) &&
		!strings.ContainsRune(" \t\r\n\v\f", rune(line[cursor+deleteAfter])) {
		deleteAfter++
	}
	for _, candidate := range candidates {
		candidate = strings.TrimRight(candidate, " ")
		if candidate == "" || !strings.HasPrefix(strings.ToLower(candidate), needle) {
			continue
		}
		if !cmp.AddCandidate(rline.Candidate{
			Replacement:  candidate,
			DeleteBefore: len(lastWord),
			DeleteAfter:  deleteAfter,
			Suffix:       " ",
		}) {
			break
		}
	}
}

// completionCandidates returns command completion candidates.
func (c *CLIInterface) completionCandidates(field []string) []string {
	// Handle top-level commands
	if len(field) == 0 || (len(field) == 1 && !strings.HasSuffix(field[0], " ")) {
		return commands
	}

	// Handle /config subcommands
	if len(field) > 0 && field[0] == "/config" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			return []string{"set", "get"}
		} else if len(field) == 2 || (len(field) == 3 && !strings.HasSuffix(field[2], " ")) {
			return AllowedConfigKeys
		}
	}

	// Handle /yolo subcommands
	if len(field) > 0 && field[0] == "/yolo" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			return []string{"on", "off", "true", "false"}
		}
	}

	// Handle /prepare subcommands
	if len(field) > 0 && field[0] == "/prepare" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			return []string{"bash", "zsh", "fish"}
		}
	}

	// Handle /kb subcommands
	if len(field) > 0 && field[0] == "/kb" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			return []string{"list", "load", "unload"}
		} else if (len(field) == 2 && field[1] == "load") || (len(field) >= 3 && field[1] == "load") {
			kbs, err := c.manager.listKBs()
			if err != nil || len(kbs) == 1 {
				return nil
			}
			return kbs
		} else if (len(field) == 2 && field[1] == "unload") || (len(field) >= 3 && field[1] == "unload") {
			var kbNames []string
			for name := range c.manager.LoadedKBs {
				kbNames = append(kbNames, name)
			}
			kbNames = append(kbNames, "--all")
			return kbNames
		}
	}

	// Handle /model subcommands
	if len(field) > 0 && field[0] == "/model" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			availableModels := c.manager.GetAvailableModels()
			if len(availableModels) <= 1 {
				return nil
			}
			return availableModels
		}
	}

	// Handle /skill subcommands
	if len(field) > 0 && field[0] == "/skill" {
		if len(field) == 1 || (len(field) == 2 && !strings.HasSuffix(field[1], " ")) {
			return []string{"list", "load", "unload", "info", "validate"}
		} else if len(field) >= 2 && (field[1] == "load" || field[1] == "info") {
			if c.manager.Skills == nil {
				return nil
			}
			var skillNames []string
			for name := range c.manager.Skills.Skills {
				skillNames = append(skillNames, name)
			}
			return skillNames
		} else if len(field) >= 2 && field[1] == "unload" {
			unloadTargets := []string{"--all"}
			if c.manager.Skills != nil {
				for name, skill := range c.manager.Skills.Skills {
					if skill.Loaded {
						unloadTargets = append(unloadTargets, name)
					}
				}
			}
			return unloadTargets
		}
	}

	return nil
}
