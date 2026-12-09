package internal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const webrouterResults = `{"provider":"nimble","query":"tmux docs","results":[` +
	`{"title":"tmux <b>docs</b>","url":"https://github.com/tmux/tmux/wiki","description":"Getting &amp; started","content":"long page text"},` +
	`{"title":"no url","url":"","description":"skipped"},` +
	`{"title":"Second","url":"https://example.org/","description":"","content":"content fallback"},` +
	`{"title":"Third","url":"https://example.net/","description":"third"}]}`

type webrouterCall struct {
	name string
	args []string
	env  []string
}

func fakeWebRouter(stdout, stderr string, err error) (*WebRouterProvider, *webrouterCall) {
	call := &webrouterCall{}
	wp := NewWebRouterProvider([]string{"uvx", "--from", "webrouter", "webrouter"}, 10)
	wp.run = func(_ context.Context, name string, args, env []string) ([]byte, []byte, error) {
		call.name, call.args, call.env = name, args, env
		return []byte(stdout), []byte(stderr), err
	}
	return wp, call
}

func TestWebRouterSearch(t *testing.T) {
	wp, call := fakeWebRouter(webrouterResults, "", nil)
	resp := wp.Search(context.Background(), "-tmux docs", 2)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %v", resp.Error)
	}
	if resp.Provider != "webrouter" || len(resp.Results) != 2 {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if resp.Results[0].Title != "tmux docs" || resp.Results[0].Snippet != "Getting & started" {
		t.Errorf("result not cleaned: %+v", resp.Results[0])
	}
	if resp.Results[1].Snippet != "content fallback" {
		t.Errorf("content fallback not used: %+v", resp.Results[1])
	}
	want := []string{"--from", "webrouter", "webrouter", "search", "--max-results", "2", "--no-data-apis", "--timeout", "9", "--", "-tmux docs"}
	if call.name != "uvx" || !slices.Equal(call.args, want) {
		t.Errorf("unexpected command: %s %q", call.name, call.args)
	}
}

func TestWebRouterLeavesKeysOut(t *testing.T) {
	t.Setenv("TAVILY_API_KEY", "secret")
	t.Setenv("BRAVE_API_KEY", "secret")
	t.Setenv("HTTPS_PROXY", "http://proxy.local:3128")
	wp, call := fakeWebRouter(webrouterResults, "", nil)
	wp.Search(context.Background(), "tmux", 5)
	for _, kv := range call.env {
		if strings.Contains(kv, "API_KEY") {
			t.Errorf("key passed to the CLI: %s", kv)
		}
	}
	if !slices.Contains(call.env, "HTTPS_PROXY=http://proxy.local:3128") {
		t.Errorf("proxy setting not passed: %q", call.env)
	}
	if !slices.ContainsFunc(call.env, func(kv string) bool { return strings.HasPrefix(kv, "PATH=") }) {
		t.Errorf("PATH not passed: %q", call.env)
	}
}

func TestWebRouterCLIError(t *testing.T) {
	stderr := "a warning line\n" + `{"error": {"type": "ProviderError", "message": "nothing could serve it"}}` + "\n"
	wp, _ := fakeWebRouter("", stderr, errors.New("exit status 1"))
	resp := wp.Search(context.Background(), "tmux", 5)
	if resp.Error == nil || resp.Error.Error() != "webrouter: ProviderError: nothing could serve it" {
		t.Errorf("unexpected error: %v", resp.Error)
	}
}

func TestWebRouterBadOutput(t *testing.T) {
	wp, _ := fakeWebRouter("not json", "", nil)
	if resp := wp.Search(context.Background(), "tmux", 5); resp.Error == nil {
		t.Errorf("expected a parse error, got %+v", resp)
	}
}

func TestWebRouterNoCLI(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	wp := NewWebRouterProvider(nil, 0)
	resp := wp.Search(context.Background(), "tmux", 5)
	if resp.Error == nil || !strings.Contains(resp.Error.Error(), "pip install webrouter") {
		t.Errorf("expected an install hint, got %v", resp.Error)
	}
	// The hint must survive SearchEngine's fallback loop to reach the user.
	engine := NewSearchEngine([]WebSearchProvider{wp}, 5, 6000)
	if resp := engine.Search(context.Background(), "tmux"); resp.Error == nil ||
		!strings.Contains(resp.Error.Error(), "pip install webrouter") {
		t.Errorf("install hint lost by SearchEngine: %v", resp.Error)
	}
}

// TestWebRouterRunsCommand runs a real child process (this test binary) that
// prints like the CLI, and checks the exit status and stderr are read.
func TestWebRouterRunsCommand(t *testing.T) {
	if os.Getenv("TMUXAI_FAKE_WEBROUTER") == "1" {
		_, _ = os.Stderr.WriteString(`{"error": {"type": "ConfigError", "message": "not set up"}}`)
		os.Exit(3)
	}
	stdout, stderr, err := runWebRouterCommand(context.Background(), os.Args[0],
		[]string{"-test.run=TestWebRouterRunsCommand"}, append(os.Environ(), "TMUXAI_FAKE_WEBROUTER=1"))
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || len(stdout) != 0 {
		t.Fatalf("unexpected result: %v %q", err, stdout)
	}
	if got := webrouterError(stderr, err).Error(); got != "webrouter: ConfigError: not set up" {
		t.Errorf("unexpected error: %s", got)
	}
}
