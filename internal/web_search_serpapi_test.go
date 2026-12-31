package internal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/alvinunreal/tmuxai/config"
)

const serpApiSearchFixture = `{"organic_results":[
	{"title":"Missing link","snippet":"Skip this row"},
	{"title":"An <b>example</b>","link":"https://example.com/a","snippet":"Text &amp; more","date":"Yesterday"},
	{"title":"Another result","link":"https://example.com/b"}
]}`

func serpApiTestClient(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	target, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{Transport: &rewriteTransport{target: target}}
}

func TestSerpApiSearchRequestAndResults(t *testing.T) {
	t.Setenv("SERPAPI_API_KEY", "env-key")
	for _, tt := range []struct {
		name, engine, apiKey, wantEngine, wantKey, wantNum string
		limit, wantResults                                 int
	}{
		{"google light default", "", "explicit-key", "google_light", "explicit-key", "", 1, 1},
		{"search index limit", "search_index", "", "search_index", "env-key", "1", 1, 1},
		{"search index cap", "search_index", "", "search_index", "env-key", "1000", 1200, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const query = "tmux tips & shortcuts"
			wantParams := url.Values{"engine": {tt.wantEngine}, "api_key": {tt.wantKey}, "q": {query}}
			if tt.wantNum != "" {
				wantParams.Set("num", tt.wantNum)
			}
			var calls atomic.Int32
			client := serpApiTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodGet || r.URL.Path != "/search.json" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				if got := r.URL.Query(); !reflect.DeepEqual(got, wantParams) {
					t.Errorf("params = %v, want %v", got, wantParams)
				}
				_, _ = io.WriteString(w, serpApiSearchFixture)
			})
			resp := NewSerpApiProvider(tt.apiKey, tt.engine, client, 5).Search(context.Background(), query, tt.limit)
			if resp.Error != nil || resp.Provider != "serpapi" || len(resp.Results) != tt.wantResults {
				t.Fatalf("unexpected response: %+v", resp)
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("sent %d requests, want 1", got)
			}
			if original := client.Transport.(*rewriteTransport).original; original.Scheme != "https" || original.Host != "serpapi.com" {
				t.Errorf("requested %s://%s, want https://serpapi.com", original.Scheme, original.Host)
			}
			want := SearchResult{Title: "An example", URL: "https://example.com/a", Snippet: "Text & more"}
			if got := resp.Results[0]; got != want {
				t.Errorf("first result = %+v, want %+v", got, want)
			}
		})
	}
}

func TestSerpApiSearchEmptyAndFailureResponses(t *testing.T) {
	const apiKey = "mock-key+with/special=chars"
	for _, tt := range []struct {
		name, engine, body, wantErr string
		status                      int
	}{
		{"google light empty", "google_light", `{"error":"Google hasn't returned any results for this query.","search_information":{"organic_results_state":"Fully empty"}}`, "", http.StatusOK},
		{"search index empty", "search_index", `{"organic_results":[]}`, "", http.StatusOK},
		{"unauthorized", "google_light", `{"error":"Invalid key: ` + apiKey + `"}`, "authentication failed", http.StatusUnauthorized},
		{"rate limited", "google_light", `{"error":"Quota exceeded"}`, "rate limited", http.StatusTooManyRequests},
		{"application error", "google_light", `{"error":"Invalid key: ` + apiKey + `"}`, "search API returned an error", http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := serpApiTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})
			resp := NewSerpApiProvider(apiKey, tt.engine, client, 5).Search(context.Background(), "q", 5)
			if tt.wantErr == "" {
				if resp.Error != nil || resp.Provider != "serpapi" || len(resp.Results) != 0 {
					t.Fatalf("expected a successful empty search, got %+v", resp)
				}
				return
			}
			if resp.Error == nil || !strings.Contains(resp.Error.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want %q", resp.Error, tt.wantErr)
			}
			assertSerpApiKeyNotExposed(t, resp.Error, apiKey)
		})
	}
}

type serpApiTransportFunc func(*http.Request) (*http.Response, error)

func (f serpApiTransportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSerpApiSearchRedactsTransportError(t *testing.T) {
	const apiKey = "mock-key+with/special=chars"
	transport := serpApiTransportFunc(func(r *http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("transport failed for %s (key: %s)", r.URL, r.URL.Query().Get("api_key"))
	})
	resp := NewSerpApiProvider(apiKey, "", &http.Client{Transport: transport}, 5).Search(context.Background(), "q", 5)
	if resp.Error == nil {
		t.Fatal("expected transport failure")
	}
	assertSerpApiKeyNotExposed(t, resp.Error, apiKey)
}

func assertSerpApiKeyNotExposed(t *testing.T, err error, apiKey string) {
	t.Helper()
	for ; err != nil; err = errors.Unwrap(err) {
		if text := err.Error(); strings.Contains(text, apiKey) || strings.Contains(text, url.QueryEscape(apiKey)) {
			t.Fatal("error chain exposed the API key")
		}
	}
}

func TestSerpApiRefusesRedirects(t *testing.T) {
	client := serpApiTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search.json" {
			http.Redirect(w, r, "/redirect?"+r.URL.RawQuery, http.StatusFound)
			return
		}
		t.Error("redirect was followed")
		_, _ = io.WriteString(w, serpApiSearchFixture)
	})
	resp := NewSerpApiProvider("mock-key", "", client, 5).Search(context.Background(), "q", 5)
	if resp.Error == nil || !strings.Contains(resp.Error.Error(), "302") {
		t.Fatalf("expected redirect response to be rejected, got %+v", resp)
	}
	assertSerpApiKeyNotExposed(t, resp.Error, "mock-key")
}

func TestInitSearchEngineSerpApi(t *testing.T) {
	t.Setenv("SERPAPI_API_KEY", "env-key")
	for _, tt := range []struct {
		name, primary, wantProvider string
		optIn, braveFails           bool
	}{
		{"explicit primary", "serpapi", "serpapi", true, false},
		{"default stays brave", "", "brave", true, false},
		{"fallback", "", "serpapi", true, true},
		{"environment key alone does not opt in", "", "", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			brave := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.braveFails {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				_, _ = io.WriteString(w, `{"web":{"results":[{"url":"https://example.com/brave"}]}}`)
			}))
			t.Cleanup(brave.Close)
			cfg := config.DefaultConfig()
			cfg.WebSearch.Enabled = true
			if tt.primary != "" {
				cfg.WebSearch.DefaultProvider = tt.primary
			}
			cfg.WebSearch.Providers["brave"] = config.WebSearchProviderCfg{BaseURL: brave.URL}
			if tt.optIn {
				cfg.WebSearch.Providers["serpapi"] = config.WebSearchProviderCfg{Engine: "search_index"}
			}
			m := &Manager{Config: cfg}
			m.initSearchEngine()
			if m.SearchEngine == nil {
				t.Fatal("search engine not initialized")
			}
			for _, provider := range m.SearchEngine.providers {
				if p, ok := provider.(*SerpApiProvider); ok {
					client := serpApiTestClient(t, func(w http.ResponseWriter, r *http.Request) {
						q := r.URL.Query()
						if q.Get("engine") != "search_index" || q.Get("api_key") != "env-key" {
							t.Error("SerpApi did not use configured engine and environment key")
						}
						_, _ = io.WriteString(w, serpApiSearchFixture)
					})
					p.client.Transport = client.Transport
				}
			}
			resp := m.SearchEngine.Search(context.Background(), "tmux tips")
			if tt.wantProvider == "" {
				if resp.Error == nil {
					t.Fatalf("expected search to fail without an opted-in fallback, got %+v", resp)
				}
				return
			}
			if resp.Error != nil || resp.Provider != tt.wantProvider || len(resp.Results) == 0 {
				t.Fatalf("expected results from %s, got %+v", tt.wantProvider, resp)
			}
		})
	}
}
