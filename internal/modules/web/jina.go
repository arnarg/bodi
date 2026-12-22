package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type jinaClient struct {
	readerBaseURL string
	searchBaseURL string
	apiKeyEnv     string
	apiKey        string
	client        *http.Client
	resolver      *net.Resolver
	allowPrivate  bool
	loadTimeout   int
}

func newJinaClient(cfg Config, key string, allowPrivate bool) *jinaClient {
	loadTimeout := int(jinaLoadTimeout.Seconds())
	if remaining := int(cfg.Timeout.Seconds()) - int(directFetchTimeout.Seconds()); remaining < loadTimeout {
		loadTimeout = remaining
	}
	if loadTimeout < 1 {
		loadTimeout = 1
	}
	return &jinaClient{
		readerBaseURL: strings.TrimRight(cfg.Jina.ReaderBaseURL, "/"),
		searchBaseURL: strings.TrimRight(cfg.Jina.SearchBaseURL, "/"),
		apiKeyEnv:     cfg.Jina.APIKeyEnv,
		apiKey:        key,
		client: &http.Client{CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			// In particular, never forward the Jina Authorization header to a
			// redirect target.
			return http.ErrUseLastResponse
		}},
		resolver:     net.DefaultResolver,
		allowPrivate: allowPrivate,
		loadTimeout:  loadTimeout,
	}
}

type jinaEnvelope struct {
	Code    int             `json:"code"`
	Status  int             `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (c *jinaClient) newRequest(ctx context.Context, endpoint string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	return req, nil
}

func (c *jinaClient) do(req *http.Request) (json.RawMessage, error) {
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Jina request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, httpStatusError("Jina", resp)
	}
	body, err := readLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return nil, fmt.Errorf("Jina response: %w", err)
	}
	var envelope jinaEnvelope
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, fmt.Errorf("decode Jina response: %w", err)
	}
	if envelope.Code != 0 && envelope.Code != 200 {
		if envelope.Message != "" {
			return nil, fmt.Errorf("Jina API code %d: %s", envelope.Code, envelope.Message)
		}
		return nil, fmt.Errorf("Jina API code %d (status %d)", envelope.Code, envelope.Status)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return nil, errors.New("Jina response contained no data")
	}
	return envelope.Data, nil
}

// Fetch reads a public URL through Jina Reader.
func (c *jinaClient) Fetch(ctx context.Context, u *url.URL) (Page, error) {
	if !c.allowPrivate {
		if _, err := lookupPublicIPs(ctx, c.resolver, u.Hostname()); err != nil {
			return Page{}, err
		}
	}
	// Prepending the complete URL is Jina Reader's public API. parseWebURL has
	// already removed the fragment and rejected embedded credentials.
	endpoint := c.readerBaseURL + "/" + u.String()
	req, err := c.newRequest(ctx, endpoint)
	if err != nil {
		return Page{}, err
	}
	req.Header.Set("X-Return-Format", "markdown")
	req.Header.Set("X-Timeout", strconv.Itoa(c.loadTimeout))
	data, err := c.do(req)
	if err != nil {
		return Page{}, err
	}
	var result struct {
		Title      string `json:"title"`
		URL        string `json:"url"`
		FinalURL   string `json:"finalUrl"`
		Content    string `json:"content"`
		HTTPStatus int    `json:"httpStatus"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return Page{}, fmt.Errorf("decode Jina Reader data: %w", err)
	}
	if result.HTTPStatus >= 400 {
		return Page{}, fmt.Errorf("Jina Reader target returned HTTP %d", result.HTTPStatus)
	}
	if strings.TrimSpace(result.Content) == "" {
		return Page{}, errors.New("Jina Reader returned empty content")
	}
	finalURL := result.FinalURL
	if finalURL == "" {
		finalURL = result.URL
	}
	if finalURL == "" {
		finalURL = u.String()
	}
	return Page{
		URL: u.String(), FinalURL: finalURL, Title: result.Title,
		Content: result.Content, Provider: "jina",
	}, nil
}

// Search returns URLs and snippets only. X-Respond-With: no-content avoids
// Jina visiting and billing for the full text of every result.
func (c *jinaClient) Search(ctx context.Context, query string) ([]SearchResult, error) {
	if c.apiKey == "" {
		return nil, fmt.Errorf("%s is not set; Jina Search requires an API key", c.apiKeyEnv)
	}
	endpoint := c.searchBaseURL + "/?" + url.Values{"q": {query}}.Encode()
	req, err := c.newRequest(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Respond-With", "no-content")
	data, err := c.do(req)
	if err != nil {
		return nil, err
	}
	var items []struct {
		Title       string `json:"title"`
		URL         string `json:"url"`
		Description string `json:"description"`
		Content     string `json:"content"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, fmt.Errorf("decode Jina Search data: %w", err)
	}
	results := make([]SearchResult, 0, len(items))
	for _, item := range items {
		snippet := item.Description
		if snippet == "" {
			snippet = item.Content
		}
		results = append(results, SearchResult{Title: item.Title, URL: item.URL, Snippet: snippet})
	}
	return results, nil
}
