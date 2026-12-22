package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/module"
)

func testModule(readerURL, searchURL, key string, allowPrivate bool) *Module {
	cfg := Config{Timeout: 5 * time.Second, MaxResults: 5, MaxChars: 12000}
	cfg.Jina.APIKeyEnv = JinaAPIKeyEnv
	cfg.Jina.ReaderBaseURL = readerURL
	cfg.Jina.SearchBaseURL = searchURL
	return newModule(cfg, key, allowPrivate)
}

func fetchRaw(raw string) json.RawMessage {
	body, _ := json.Marshal(map[string]string{"url": raw})
	return body
}

func callFetch(m *Module, rawURL string) (Page, error) {
	out, err := m.fetch(context.Background(), agent.Env{}, fetchRaw(rawURL))
	if err != nil {
		return Page{}, err
	}
	var page Page
	if err := json.Unmarshal([]byte(out), &page); err != nil {
		return Page{}, fmt.Errorf("invalid tool JSON: %w", err)
	}
	return page, nil
}

func TestFetchDirectHTTP(t *testing.T) {
	var jinaCalls atomic.Int32
	jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jinaCalls.Add(1)
		http.Error(w, "unexpected Jina call", http.StatusInternalServerError)
	}))
	defer jina.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Fragment != "" {
			t.Errorf("fragment sent in HTTP request: %q", r.URL.Fragment)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, `<!doctype html><html><head><title>A &amp; B</title><style>ignore style</style></head>
			<body><nav>ignore navigation</nav><main><h1>Hello</h1><p>Static <strong>content</strong> &amp; text.</p></main>
			<footer>ignore footer</footer></body></html>`)
	}))
	defer target.Close()
	m := testModule(jina.URL, jina.URL, "key", true)

	page, err := callFetch(m, target.URL+"/article#section")
	if err != nil {
		t.Fatal(err)
	}
	if page.Provider != "http" || page.Title != "A & B" || page.FinalURL != target.URL+"/article" || page.URL != target.URL+"/article" {
		t.Errorf("page = %+v", page)
	}
	if !strings.Contains(page.Content, "Hello\nStatic content & text.") {
		t.Errorf("content = %q", page.Content)
	}
	for _, unwanted := range []string{"ignore navigation", "ignore style", "ignore footer"} {
		if strings.Contains(page.Content, unwanted) {
			t.Errorf("content contains %q: %q", unwanted, page.Content)
		}
	}
	if !page.Untrusted || page.Truncated {
		t.Errorf("flags = untrusted %v, truncated %v", page.Untrusted, page.Truncated)
	}
	if jinaCalls.Load() != 0 {
		t.Errorf("Jina called %d times for a readable direct response", jinaCalls.Load())
	}
}

func TestFetchDirectReadablePageWithScript(t *testing.T) {
	// A tracking or analytics script does not make an otherwise readable short
	// page a JavaScript shell.
	const text = "This domain is for use in documentation examples without needing permission. This is not a service; avoid relying on it for testing and monitoring purposes."
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, `<html><head><script src="/analytics.js"></script></head><body><p>`+text+`</p></body></html>`)
	}))
	defer target.Close()
	m := testModule(target.URL, target.URL, "", true)
	page, err := callFetch(m, target.URL)
	if err != nil {
		t.Fatal(err)
	}
	if page.Provider != "http" || page.Content != text {
		t.Errorf("page = %+v", page)
	}
}

func TestFetchFallsBackToJina(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler http.HandlerFunc
	}{
		{name: "JavaScript shell", handler: func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, `<html><head><script src="app.js"></script></head><body>Loading…</body></html>`)
		}},
		{name: "bot response", handler: func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "blocked", http.StatusForbidden)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var targetCalls, jinaCalls atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				targetCalls.Add(1)
				test.handler(w, r)
			}))
			defer target.Close()
			jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				jinaCalls.Add(1)
				if !strings.Contains(r.RequestURI, "/http://") || r.URL.Query().Get("q") != "hello" {
					t.Errorf("Reader URI does not preserve target URL and query: %q", r.RequestURI)
				}
				if r.Header.Get("Accept") != "application/json" || r.Header.Get("Authorization") != "Bearer key" ||
					r.Header.Get("X-Return-Format") != "markdown" || r.Header.Get("X-Timeout") == "" {
					t.Errorf("Reader headers = %+v", r.Header)
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"code":200,"data":{"title":"Rendered","url":%q,"finalUrl":%q,"content":"# Rendered\n\nHello from JavaScript","httpStatus":200}}`, target.URL, target.URL)
			}))
			defer jina.Close()
			m := testModule(jina.URL, jina.URL, "key", true)

			page, err := callFetch(m, target.URL+"/app?q=hello")
			if err != nil {
				t.Fatal(err)
			}
			if page.Provider != "jina" || page.Title != "Rendered" || !strings.Contains(page.Content, "Hello from JavaScript") {
				t.Errorf("page = %+v", page)
			}
			if targetCalls.Load() != 1 || jinaCalls.Load() != 1 {
				t.Errorf("calls: direct=%d Jina=%d", targetCalls.Load(), jinaCalls.Load())
			}
		})
	}
}

func TestFetchDoesNotFallBackOn404(t *testing.T) {
	var jinaCalls atomic.Int32
	jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jinaCalls.Add(1)
		io.WriteString(w, `{}`)
	}))
	defer jina.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not here", http.StatusNotFound)
	}))
	defer target.Close()
	m := testModule(jina.URL, jina.URL, "key", true)

	_, err := callFetch(m, target.URL)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want 404", err)
	}
	if jinaCalls.Load() != 0 {
		t.Errorf("Jina called %d times for a 404", jinaCalls.Load())
	}
}

func TestFetchBlocksPrivateAddressBeforeJina(t *testing.T) {
	var targetCalls, jinaCalls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls.Add(1)
		io.WriteString(w, "secret")
	}))
	defer target.Close()
	jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jinaCalls.Add(1)
		io.WriteString(w, `{}`)
	}))
	defer jina.Close()
	// allowPrivate is false here, as it is through the production factory.
	// Only the trusted fake Jina endpoint itself is local.
	m := testModule(jina.URL, jina.URL, "key", false)

	_, err := callFetch(m, target.URL)
	var unsafe *unsafeURLError
	if !errors.As(err, &unsafe) {
		t.Fatalf("err = %v, want unsafeURLError", err)
	}
	if targetCalls.Load() != 0 || jinaCalls.Load() != 0 {
		t.Errorf("private target reached direct=%d Jina=%d", targetCalls.Load(), jinaCalls.Load())
	}
}

func TestSearch(t *testing.T) {
	var calls atomic.Int32
	jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/" || r.URL.Query().Get("q") != "bodi web search" {
			t.Errorf("search URL = %s", r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer key" || r.Header.Get("X-Respond-With") != "no-content" || r.Header.Get("Accept") != "application/json" {
			t.Errorf("search headers = %+v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"code":200,"data":[
			{"title":"First","url":"https://example.com/1","description":"First snippet","content":"full text"},
			{"title":"Second","url":"https://example.com/2","content":"Second snippet"}
		]}`)
	}))
	defer jina.Close()
	m := testModule(jina.URL, jina.URL, "key", true)
	raw := json.RawMessage(`{"query":" bodi web search ","limit":1}`)
	out, err := m.search(context.Background(), agent.Env{}, raw)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Provider  string         `json:"provider"`
		Untrusted bool           `json:"untrusted"`
		Results   []SearchResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if got.Provider != "jina" || !got.Untrusted || len(got.Results) != 1 {
		t.Fatalf("output = %+v", got)
	}
	if got.Results[0].Title != "First" || got.Results[0].Snippet != "First snippet" {
		t.Errorf("result = %+v", got.Results[0])
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d", calls.Load())
	}
}

func TestSearchRequiresKey(t *testing.T) {
	var calls atomic.Int32
	jina := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer jina.Close()
	m := testModule(jina.URL, jina.URL, "", true)
	_, err := m.search(context.Background(), agent.Env{}, json.RawMessage(`{"query":"anything"}`))
	if err == nil || !strings.Contains(err.Error(), JinaAPIKeyEnv) {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 0 {
		t.Errorf("search made %d requests without a key", calls.Load())
	}
}

func TestFetchTruncatesUTF8Content(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, strings.Repeat("é", 50))
	}))
	defer target.Close()
	m := testModule(target.URL, target.URL, "", true)
	m.cfg.MaxChars = 10
	page, err := callFetch(m, target.URL)
	if err != nil {
		t.Fatal(err)
	}
	if !page.Truncated || !strings.HasPrefix(page.Content, strings.Repeat("é", 10)) || !strings.Contains(page.Content, "(truncated)") {
		t.Errorf("content = %q, truncated = %v", page.Content, page.Truncated)
	}
	if !utf8.ValidString(page.Content) {
		t.Error("truncated content is not UTF-8")
	}
}

func TestParseWebURL(t *testing.T) {
	for _, raw := range []string{
		"", "example.com", "ftp://example.com/a", "file:///etc/passwd",
		"http://user:secret@example.com/", "http:///missing-host",
	} {
		if _, err := parseWebURL(raw); err == nil {
			t.Errorf("parseWebURL(%q) succeeded", raw)
		}
	}
	u, err := parseWebURL(" https://example.com/a?q=1#fragment ")
	if err != nil {
		t.Fatal(err)
	}
	if u.String() != "https://example.com/a?q=1" {
		t.Errorf("URL = %q", u.String())
	}
}

func TestPublicIPChecks(t *testing.T) {
	for _, raw := range []string{
		"127.0.0.1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "198.18.0.1", "0.0.0.0",
		"255.255.255.255", "::1", "fc00::1", "fe80::1", "ff02::1",
	} {
		if isPublicIP(net.ParseIP(raw)) {
			t.Errorf("%s considered public", raw)
		}
	}
	for _, raw := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !isPublicIP(net.ParseIP(raw)) {
			t.Errorf("%s considered non-public", raw)
		}
	}
	for _, raw := range []string{"127.0.0.1", "169.254.169.254", "::1"} {
		_, err := lookupPublicIPs(context.Background(), nil, raw)
		var unsafe *unsafeURLError
		if !errors.As(err, &unsafe) {
			t.Errorf("lookupPublicIPs(%q) err = %v", raw, err)
		}
	}
}

func TestNewConfigAndValidation(t *testing.T) {
	t.Setenv(JinaAPIKeyEnv, "")
	m, err := New(context.Background(), module.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, &yaml.Node{})
	if err != nil {
		t.Fatal(err)
	}
	webModule := m.(*Module)
	if webModule.cfg.Timeout != 45*time.Second || webModule.cfg.MaxResults != 5 || webModule.cfg.MaxChars != 12000 ||
		webModule.cfg.Jina.ReaderBaseURL != "https://r.jina.ai" || webModule.cfg.Jina.SearchBaseURL != "https://s.jina.ai" {
		t.Errorf("defaults = %+v", webModule.cfg)
	}
	checks := webModule.Check(context.Background())
	if len(checks) != 2 || !checks[0].Skip || checks[1].Skip {
		t.Errorf("checks = %+v", checks)
	}

	for _, body := range []string{"timeout: 1s", "max_results: 6", "unknown: true", `jina: {reader_base_url: "relative"}`} {
		var node yaml.Node
		if err := yaml.Unmarshal([]byte(body), &node); err != nil {
			t.Fatal(err)
		}
		if _, err := New(context.Background(), module.Deps{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, &node); err == nil {
			t.Errorf("New accepted config %q", body)
		}
	}
}
