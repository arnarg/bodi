package web

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

var (
	errFallback = errors.New("direct HTTP could not provide readable content")
	errRedirect = errors.New("redirect rejected")
)

type directClient struct {
	client       *http.Client
	resolver     *net.Resolver
	dialer       *net.Dialer
	allowPrivate bool
}

func newDirectClient(allowPrivate bool) *directClient {
	d := &directClient{
		resolver:     net.DefaultResolver,
		dialer:       &net.Dialer{Timeout: directFetchTimeout, KeepAlive: 30 * time.Second},
		allowPrivate: allowPrivate,
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// A proxy would receive the original target instead of our checked dial,
	// so direct fetching deliberately does not use HTTP(S)_PROXY.
	transport.Proxy = nil
	transport.DialContext = d.dialContext
	d.client = &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("%w: stopped after 5", errRedirect)
			}
			if _, err := parseWebURL(req.URL.String()); err != nil {
				return &unsafeURLError{Host: req.URL.Hostname(), Reason: err.Error()}
			}
			return nil
		},
	}
	return d
}

func (c *directClient) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if c.allowPrivate {
		return c.dialer.DialContext(ctx, network, addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := lookupPublicIPs(ctx, c.resolver, host)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, ip := range ips {
		conn, err := c.dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no usable address")
	}
	return nil, lastErr
}

// Fetch gets and extracts one page. errFallback means Jina may succeed;
// validation errors, explicit client errors and most HTTP errors do not.
func (c *directClient) Fetch(ctx context.Context, u *url.URL) (Page, error) {
	attempt, cancel := context.WithTimeout(ctx, directFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(attempt, http.MethodGet, u.String(), nil)
	if err != nil {
		return Page{}, err
	}
	req.Header.Set("User-Agent", "bodi/1.0 (+https://github.com/arnarg/bodi)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json,text/plain;q=0.9,*/*;q=0.1")
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		var unsafe *unsafeURLError
		if errors.As(err, &unsafe) {
			return Page{}, unsafe
		}
		// Redirect policy errors are not network failures worth retrying.
		if errors.Is(err, errRedirect) {
			return Page{}, err
		}
		return Page{}, fmt.Errorf("%w: %v", errFallback, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := httpStatusError("direct HTTP", resp)
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return Page{}, fmt.Errorf("%w: %v", errFallback, err)
		}
		return Page{}, err
	}
	body, err := readLimited(resp.Body, maxResponseBytes)
	if err != nil {
		if ctx.Err() != nil {
			return Page{}, ctx.Err()
		}
		return Page{}, fmt.Errorf("%w: %v", errFallback, err)
	}
	page, usable, err := extractDirectPage(u, resp, body)
	if err != nil || !usable {
		if err == nil {
			err = errors.New("page has too little static text and appears to require JavaScript")
		}
		return Page{}, fmt.Errorf("%w: %v", errFallback, err)
	}
	return page, nil
}

func httpStatusError(provider string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(body))
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	if msg == "" {
		return fmt.Errorf("%s: %s", provider, resp.Status)
	}
	return fmt.Errorf("%s: %s: %s", provider, resp.Status, msg)
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return body, nil
}

func extractDirectPage(u *url.URL, resp *http.Response, body []byte) (Page, bool, error) {
	page := Page{URL: u.String(), FinalURL: resp.Request.URL.String(), Provider: "http"}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = http.DetectContentType(body)
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.TrimSpace(strings.Split(contentType, ";")[0])
	}
	switch {
	case mediaType == "text/html" || mediaType == "application/xhtml+xml":
		title, content, hasScript, err := extractHTML(body)
		if err != nil {
			return Page{}, false, err
		}
		page.Title = title
		page.Content = content
		// A script plus a tiny amount of static text is commonly an empty
		// JavaScript app shell rather than a useful short article.
		usable := content != "" && (!hasScript || utf8.RuneCountInString(content) >= 100)
		return page, usable, nil
	case strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" ||
		mediaType == "application/xml" || strings.HasSuffix(mediaType, "+xml"):
		page.Content = strings.TrimSpace(string(body))
		return page, page.Content != "", nil
	default:
		return Page{}, false, fmt.Errorf("unsupported content type %q", mediaType)
	}
}

func extractHTML(body []byte) (title, content string, hasScript bool, err error) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", "", false, fmt.Errorf("parse HTML: %w", err)
	}
	title = normalizeText(findTitle(doc))
	var out strings.Builder
	skip := map[string]bool{
		"script": true, "style": true, "noscript": true, "template": true,
		"svg": true, "canvas": true, "iframe": true, "title": true,
		"nav": true, "footer": true, "aside": true, "form": true,
		"button": true, "select": true, "textarea": true,
	}
	block := map[string]bool{
		"br": true, "p": true, "div": true, "hr": true,
		"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
		"li": true, "ul": true, "ol": true, "tr": true, "table": true,
		"section": true, "article": true, "main": true, "header": true,
		"blockquote": true, "pre": true,
	}
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			if n.Data == "script" {
				hasScript = true
			}
			if skip[n.Data] {
				return
			}
			if block[n.Data] {
				out.WriteByte('\n')
			}
		}
		if n.Type == html.TextNode {
			out.WriteString(strings.Join(strings.Fields(n.Data), " "))
			out.WriteByte(' ')
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
		if n.Type == html.ElementNode && block[n.Data] {
			out.WriteByte('\n')
		}
	}
	walk(doc)
	return title, normalizeText(out.String()), hasScript, nil
}

func findTitle(n *html.Node) string {
	if n.Type == html.ElementNode && n.Data == "title" {
		var out strings.Builder
		var text func(*html.Node)
		text = func(n *html.Node) {
			if n.Type == html.TextNode {
				out.WriteString(n.Data)
			}
			for child := n.FirstChild; child != nil; child = child.NextSibling {
				text(child)
			}
		}
		text(n)
		return out.String()
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if title := findTitle(child); title != "" {
			return title
		}
	}
	return ""
}

func normalizeText(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if fields := strings.Fields(line); len(fields) > 0 {
			out = append(out, strings.Join(fields, " "))
		}
	}
	return strings.Join(out, "\n")
}
