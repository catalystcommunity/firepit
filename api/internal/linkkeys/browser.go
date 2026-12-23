package linkkeys

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
)

// ErrNotLinkkeysDomain means that a domain publishes no linkkeys DNS records,
// so nobody can sign in with it.
var ErrNotLinkkeysDomain = errors.New("linkkeys: the domain publishes no linkkeys records")

// TXTLookup is the signature of net.LookupTXT.
type TXTLookup func(name string) ([]string, error)

// NormalizeDomain lowercases an identity domain and checks that it is a DNS
// name with at least two labels.
func NormalizeDomain(domain string) (string, error) {
	d := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domain)), ".")
	if len(d) == 0 || len(d) > 253 || !strings.Contains(d, ".") {
		return "", fmt.Errorf("%q is not a domain", domain)
	}
	for _, label := range strings.Split(d, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.Trim(label, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return "", fmt.Errorf("%q is not a domain", domain)
		}
	}
	return d, nil
}

// ResolveBrowserBase returns the https base of the identity provider for
// domain. It reads the https= value of the _linkkeys_apis TXT record, which
// has no scheme and can have a path. Without that value the base is
// https://<domain>. The base is only a service location: trust stays with the
// keys that _linkkeys.<domain> publishes, so a domain without that record
// gives ErrNotLinkkeysDomain.
func ResolveBrowserBase(lookup TXTLookup, domain string) (string, error) {
	keys, err := lookup("_linkkeys." + domain)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return "", ErrNotLinkkeysDomain
		}
		return "", fmt.Errorf("linkkeys: looking up %s: %w", domain, err)
	}
	published := false
	for _, txt := range keys {
		published = published || parseLinkkeysTXT(txt)["fp"] != ""
	}
	if !published {
		return "", ErrNotLinkkeysDomain
	}

	apis, err := lookup("_linkkeys_apis." + domain)
	if err != nil {
		var dnsErr *net.DNSError
		if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
			return "", fmt.Errorf("linkkeys: looking up %s: %w", domain, err)
		}
	}
	for _, txt := range apis {
		host := strings.TrimRight(parseLinkkeysTXT(txt)["https"], "/")
		if host == "" {
			continue
		}
		base := "https://" + host
		u, err := url.Parse(base)
		if err == nil && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && u.Fragment == "" {
			return base, nil
		}
	}
	return "https://" + domain, nil
}
