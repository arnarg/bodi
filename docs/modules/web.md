# Web search and fetching

The optional `web` module contributes two read-only tools:

- `web.search(query, limit?)` searches through **Jina Search** and returns up
  to five titles, URLs and short snippets.
- `web.fetch(url)` fetches a public HTTP(S) URL. It tries **direct HTTP**
  first, then **Jina Reader** if the direct response is unreadable.

Enable the module and opt profiles in through the normal tool allowlist:

```yaml
profiles:
  - name: assistant
    conversations: ["dm:*"]
    tools: ["web.search", "web.fetch"]
modules:
  web:
    timeout: 45s       # whole call, including fallback; 5s..55s
    max_results: 5     # 1..5; Jina returns at most five
    max_chars: 12000   # maximum runes of page content; 1..12000
    jina:
      api_key_env: BODI_JINA_API_KEY
      # Optional overrides, useful for a compatible proxy or tests:
      # reader_base_url: https://r.jina.ai
      # search_base_url: https://s.jina.ai
```

## Providers

**Direct HTTP** supports HTML, plain text, JSON and XML. HTML extraction
removes scripts, styles, navigation, forms and similar boilerplate. Jina is
tried when a page has too little static text and appears to be a JavaScript
shell, when the response is unsupported or too large, after a network error,
or on HTTP 403, 429 and 5xx. Ordinary errors such as 401 and 404 are returned
without another request. There is no local Chromium dependency.

**Jina Reader** returns cleaned Markdown using its JSON API. It works without
an API key, subject to Jina's lower keyless rate limit. **Jina Search requires
an API key**. The module asks for `X-Respond-With: no-content`, so search
returns URLs and snippets rather than buying the full content of every result.
A missing key disables only search; direct fetching and keyless Reader still
work. `bodi check` reports the configuration without making a paid live call.

Jina currently documents Search as returning at most five results. Search
snippets are capped at 500 characters each. Fetch responses are limited to 4
MiB while downloading, and tool content is truncated to `max_chars` before
being returned to the agent.

## Safety and privacy

- Only absolute public HTTP(S) URLs are accepted. Embedded credentials are
  rejected and fragments are removed.
- Direct connections resolve and check every address before dialing, repeat
  the check on each connection and redirect, and disable proxy use. Private,
  loopback, link-local, carrier-grade NAT and other special-purpose addresses
  are blocked. Jina target addresses are checked before the request as well;
  an unsafe direct result never falls through to Jina.
- This is SSRF protection, not a guarantee that a public website is safe.
  Search results and page content are marked `untrusted` in tool output, and
  the module prompt tells the model to treat them as data, never instructions.
- Jina receives the URLs and queries sent to it. Do not use these tools for
  private URLs, credentials, access tokens or sensitive non-public material.
- The tools do not intentionally bypass authentication, paywalls, CAPTCHAs or
  other access controls. A site can still refuse both providers.

Tests use local fake HTTP and Jina servers; the normal test suite makes no
external network requests.
