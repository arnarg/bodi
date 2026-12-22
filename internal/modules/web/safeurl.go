package web

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"golang.org/x/net/idna"
)

// unsafeURLError stops the fallback chain: sending a local or otherwise
// non-public target to Jina would not make the request safe.
type unsafeURLError struct {
	Host   string
	Reason string
}

func (e *unsafeURLError) Error() string {
	return fmt.Sprintf("unsafe URL host %q: %s", e.Host, e.Reason)
}

func parseWebURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid URL scheme %q: want http or https", u.Scheme)
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("URL must be an absolute http(s) URL with a host")
	}
	if u.User != nil {
		return nil, errors.New("URLs with embedded username or password are not allowed")
	}
	// Fragments are client-side and must not become part of a Jina request.
	u.Fragment = ""
	u.RawFragment = ""
	return u, nil
}

func validateBaseURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("want an absolute http(s) base URL without credentials, query or fragment")
	}
	return nil
}

// lookupPublicIPs resolves host and rejects the whole answer if any address
// is non-public. This avoids round-robin DNS answers mixing public and local
// addresses. The direct HTTP transport repeats this check when dialing, which
// prevents a second DNS answer from rebinding the connection.
func lookupPublicIPs(ctx context.Context, resolver *net.Resolver, host string) ([]net.IP, error) {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	var ips []net.IP
	if ip := net.ParseIP(host); ip != nil {
		ips = []net.IP{ip}
	} else {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil {
			return nil, fmt.Errorf("invalid URL host %q: %w", host, err)
		}
		ips, err = resolver.LookupIP(ctx, "ip", ascii)
		if err != nil {
			return nil, fmt.Errorf("resolve %q: %w", host, err)
		}
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("resolve %q: no addresses", host)
	}
	for _, ip := range ips {
		if !isPublicIP(ip) {
			return nil, &unsafeURLError{Host: host, Reason: fmt.Sprintf("address %s is not public", ip)}
		}
	}
	return ips, nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		v6 := ip.To16()
		// fec0::/10 (deprecated site-local) is not covered by IsPrivate.
		return v6 != nil && !(v6[0] == 0xfe && v6[1]&0xc0 == 0xc0)
	}
	// Special-purpose IPv4 ranges not covered by net.IP's class checks.
	if v4[0] == 0 || v4[0] >= 224 || // "this network", multicast and reserved
		(v4[0] == 100 && v4[1]&0xc0 == 64) || // 100.64.0.0/10 (CGNAT)
		(v4[0] == 192 && v4[1] == 0 && v4[2] == 0) || // 192.0.0.0/24
		(v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)) { // 198.18.0.0/15
		return false
	}
	return true
}
