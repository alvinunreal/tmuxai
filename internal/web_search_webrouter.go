package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/alvinunreal/tmuxai/logger"
)

// webrouterMinTimeoutSeconds is the shortest time the CLI gets: it starts a
// Python process, and through uvx the first run also downloads the package.
const webrouterMinTimeoutSeconds = 20

// webrouterEnvKeep lists the environment variables passed to the CLI. Every
// other variable, API keys included, is left out, so searches stay on
// WebRouter's keyless backends and nothing is billed to a key that happens to
// be in tmuxai's environment.
var webrouterEnvKeep = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true,
	"TMPDIR": true, "TEMP": true, "TMP": true, "LANG": true, "LC_ALL": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true,
	"SSL_CERT_FILE": true, "SSL_CERT_DIR": true, "REQUESTS_CA_BUNDLE": true,
	"SYSTEMROOT": true, "APPDATA": true, "LOCALAPPDATA": true, "USERPROFILE": true,
	"PATHEXT": true, "COMSPEC": true,
}

// webrouterRunner runs the CLI and returns its stdout and stderr.
type webrouterRunner func(ctx context.Context, name string, args, env []string) (stdout, stderr []byte, err error)

// WebRouterProvider adapts WebRouter's `webrouter search` CLI to
// WebSearchProvider. It needs no API key: the CLI searches through WebRouter's
// keyless backends. It uses `webrouter` from PATH (pip install webrouter, or
// uv tool install webrouter), else runs it through `uvx`.
type WebRouterProvider struct {
	command []string
	timeout time.Duration
	run     webrouterRunner
}

// NewWebRouterProvider creates a WebRouterProvider. command is the CLI to run
// (for example []string{"webrouter"}); when empty it is found on PATH.
func NewWebRouterProvider(command []string, timeoutSeconds int) *WebRouterProvider {
	if len(command) == 0 {
		command = findWebRouterCommand()
	}
	if timeoutSeconds < webrouterMinTimeoutSeconds {
		timeoutSeconds = webrouterMinTimeoutSeconds
	}
	return &WebRouterProvider{
		command: command,
		timeout: time.Duration(timeoutSeconds) * time.Second,
		run:     runWebRouterCommand,
	}
}

func findWebRouterCommand() []string {
	if path, err := exec.LookPath("webrouter"); err == nil {
		return []string{path}
	}
	if path, err := exec.LookPath("uvx"); err == nil {
		return []string{path, "--from", "webrouter", "webrouter"}
	}
	return nil
}

func runWebRouterCommand(ctx context.Context, name string, args, env []string) ([]byte, []byte, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = env
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func webrouterEnv() []string {
	env := make([]string, 0, len(webrouterEnvKeep))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if webrouterEnvKeep[strings.ToUpper(name)] || strings.HasPrefix(name, "LC_") ||
			strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "UV_") {
			env = append(env, kv)
		}
	}
	return env
}

func (wp *WebRouterProvider) Name() string {
	return "webrouter"
}

func (wp *WebRouterProvider) Search(ctx context.Context, query string, maxResults int) SearchResponse {
	logger.Debug("WebRouter search: %s (maxResults=%d)", query, maxResults)
	if len(wp.command) == 0 {
		return SearchResponse{Error: fmt.Errorf("webrouter: CLI not found; install it with `pip install webrouter` or `uv tool install webrouter`, or install uv to run it through uvx")}
	}
	if maxResults <= 0 {
		maxResults = 5
	}

	ctx, cancel := context.WithTimeout(ctx, wp.timeout)
	defer cancel()
	args := append(append([]string{}, wp.command[1:]...),
		"search", "--max-results", strconv.Itoa(maxResults), "--no-data-apis",
		"--timeout", strconv.Itoa(int(wp.timeout.Seconds())-2), "--", query)
	stdout, stderr, err := wp.run(ctx, wp.command[0], args, webrouterEnv())
	if err != nil {
		if ctx.Err() != nil {
			return SearchResponse{Error: fmt.Errorf("webrouter: search timed out after %s", wp.timeout)}
		}
		logger.Error("WebRouter: search failed for query %q: %v", query, err)
		return SearchResponse{Error: webrouterError(stderr, err)}
	}

	var result struct {
		Results []struct {
			Title       string `json:"title"`
			URL         string `json:"url"`
			Description string `json:"description"`
			Content     string `json:"content"`
		} `json:"results"`
	}
	if err := json.Unmarshal(stdout, &result); err != nil {
		return SearchResponse{Error: fmt.Errorf("webrouter: failed to parse output: %w", err)}
	}

	results := make([]SearchResult, 0, len(result.Results))
	for _, r := range result.Results {
		if r.URL == "" {
			continue
		}
		snippet := r.Description
		if snippet == "" {
			snippet = r.Content
		}
		results = append(results, SearchResult{
			Title:   cleanSnippet(r.Title),
			URL:     r.URL,
			Snippet: cleanSnippet(snippet),
		})
		if len(results) >= maxResults {
			break
		}
	}
	return SearchResponse{Results: results, Provider: "webrouter"}
}

// webrouterError reads the CLI's {"error": {"type", "message"}}, the last line
// of stderr.
func webrouterError(stderr []byte, err error) error {
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	lines := bytes.Split(bytes.TrimSpace(stderr), []byte("\n"))
	if json.Unmarshal(lines[len(lines)-1], &payload) == nil && payload.Error.Message != "" {
		return fmt.Errorf("webrouter: %s: %s", payload.Error.Type, payload.Error.Message)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("webrouter: exited with status %d", exitErr.ExitCode())
	}
	return fmt.Errorf("webrouter: %w", err)
}
