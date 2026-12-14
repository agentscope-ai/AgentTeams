package runtimeconfig

import (
	"fmt"
	"net/url"
	"strings"
)

// ParseGatewayURL validates a runtime-native AI gateway override. The managed
// worker sends its Controller-issued gateway key to this endpoint, so the
// override is an absolute HTTP(S) URL without embedded credentials, query or
// fragment. Runtime adapters additionally restrict it to the origin of the
// gateway route the Controller already resolved for the member; see
// SameGatewayOrigin.
func ParseGatewayURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("must be a non-empty URL")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("must be a valid URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("must use http or https")
	}
	if parsed.Host == "" || parsed.Hostname() == "" {
		return nil, fmt.Errorf("must include a host")
	}
	if parsed.User != nil {
		return nil, fmt.Errorf("must not embed credentials")
	}
	if parsed.RawQuery != "" || parsed.ForceQuery {
		return nil, fmt.Errorf("must not include a query string")
	}
	if parsed.Fragment != "" {
		return nil, fmt.Errorf("must not include a fragment")
	}
	return parsed, nil
}

// ValidateGatewayOverride validates a submitted gateway base URL override and
// enforces the invariant that an override may change the path but never the
// origin of the gateway the Controller resolved for the member.
//
// currentRaw is the stored desired.model.gatewayUrl (empty when no override is
// set). A non-empty current value that does not parse is rejected instead of
// skipping the origin comparison: an unparseable current value cannot be
// proven to share the submitted origin, so the write fails closed.
func ValidateGatewayOverride(currentRaw, submitted string) (*url.URL, error) {
	parsed, err := ParseGatewayURL(submitted)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(currentRaw) == "" {
		return parsed, nil
	}
	current, err := ParseGatewayURL(currentRaw)
	if err != nil {
		return nil, fmt.Errorf("stored gateway URL is malformed (%v); refusing to change the gateway origin", err)
	}
	if !SameGatewayOrigin(current, parsed) {
		return nil, fmt.Errorf("must share the current gateway origin %s; change the model provider in the unified model selector to change gateways", GatewayOrigin(current))
	}
	return parsed, nil
}

// SameGatewayOrigin reports whether two absolute gateway URLs address the same
// scheme, host and port (default ports included). The override may change the
// path, never where the gateway key is sent.
func SameGatewayOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return gatewayOriginKey(a) == gatewayOriginKey(b)
}

// GatewayOrigin returns the human-readable scheme://host[:port] of a validated
// gateway URL, for validation messages.
func GatewayOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
}

func gatewayOriginKey(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if port == "" {
		switch scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	return scheme + "://" + host + ":" + port
}
