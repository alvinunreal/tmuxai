package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

const serpApiEndpoint = "https://serpapi.com/search.json"

// SerpApiProvider adapts SerpApi to WebSearchProvider.
type SerpApiProvider struct {
	apiKey string
	engine string
	client http.Client
}

// NewSerpApiProvider creates a SerpApiProvider. An empty apiKey reads
// SERPAPI_API_KEY from the environment, and an empty engine selects google_light.
func NewSerpApiProvider(apiKey, engine string, hc *http.Client, timeoutSeconds int) *SerpApiProvider {
	if apiKey == "" {
		apiKey = os.Getenv("SERPAPI_API_KEY")
	}
	if engine == "" {
		engine = "google_light"
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 10
	}
	p := &SerpApiProvider{apiKey: apiKey, engine: engine}
	if hc != nil {
		p.client = *hc
	}
	if p.client.Timeout == 0 {
		p.client.Timeout = time.Duration(timeoutSeconds) * time.Second
	}
	// The key is in the request URL; never send it (or the Referer) to a redirect target.
	p.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return p
}

func (p *SerpApiProvider) Name() string {
	return "serpapi"
}

func (p *SerpApiProvider) Search(ctx context.Context, query string, maxResults int) SearchResponse {
	if p.apiKey == "" {
		return SearchResponse{Error: errors.New("serpapi: set api_key or SERPAPI_API_KEY")}
	}
	if maxResults <= 0 {
		maxResults = 5
	}
	params := url.Values{
		"engine":  {p.engine},
		"q":       {query},
		"api_key": {p.apiKey},
	}
	switch p.engine {
	case "google_light":
		// This engine ignores num; limit the results locally.
	case "search_index":
		params.Set("num", strconv.Itoa(min(maxResults, 1000)))
	default:
		return SearchResponse{Error: errors.New("serpapi: engine must be google_light or search_index")}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, serpApiEndpoint, nil)
	if err != nil {
		return SearchResponse{Error: errors.New("serpapi: failed to create request")}
	}
	req.URL.RawQuery = params.Encode()
	req.Header.Set("Accept", "application/json")

	// Do not expose transport errors or upstream error text, which can include the key.
	resp, err := p.client.Do(req)
	if err != nil {
		return SearchResponse{Error: errors.New("serpapi: request failed")}
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return SearchResponse{Error: errors.New("serpapi: authentication failed; check SERPAPI_API_KEY")}
	case http.StatusTooManyRequests:
		return SearchResponse{Error: errors.New("serpapi: rate limited or search quota exhausted")}
	case http.StatusOK:
	default:
		return SearchResponse{Error: fmt.Errorf("serpapi: unexpected status %d", resp.StatusCode)}
	}

	var result struct {
		Error             string `json:"error"`
		SearchInformation struct {
			OrganicResultsState string `json:"organic_results_state"`
		} `json:"search_information"`
		OrganicResults []struct {
			Title   string `json:"title"`
			Link    string `json:"link"`
			Snippet string `json:"snippet"`
		} `json:"organic_results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8*1024*1024)).Decode(&result); err != nil {
		return SearchResponse{Error: errors.New("serpapi: failed to read search response")}
	}
	if result.Error != "" {
		if result.SearchInformation.OrganicResultsState == "Fully empty" {
			return SearchResponse{Provider: p.Name(), Results: []SearchResult{}}
		}
		return SearchResponse{Error: errors.New("serpapi: search API returned an error")}
	}

	results := make([]SearchResult, 0, min(len(result.OrganicResults), maxResults))
	for _, r := range result.OrganicResults {
		if r.Link == "" {
			continue
		}
		results = append(results, SearchResult{
			Title:   cleanSnippet(r.Title),
			URL:     r.Link,
			Snippet: cleanSnippet(r.Snippet),
		})
		if len(results) == maxResults {
			break
		}
	}
	return SearchResponse{Provider: p.Name(), Results: results}
}
