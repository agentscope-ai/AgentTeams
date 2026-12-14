package runtimeconfig

import (
	"strings"
	"testing"
)

func TestParseGatewayURL(t *testing.T) {
	valid := []string{
		"http://192.168.54.107:6867",
		"https://higress.example:7113/v1",
		"https://gateway.example:443",
	}
	for _, raw := range valid {
		if _, err := ParseGatewayURL(raw); err != nil {
			t.Errorf("ParseGatewayURL(%q) = %v", raw, err)
		}
	}
	invalid := []string{
		"",
		"://bad",
		"ftp://gateway.example",
		"https://",
		"https://user:pass@gateway.example",
		"https://gateway.example/v1?token=1",
		"https://gateway.example/v1#frag",
	}
	for _, raw := range invalid {
		if _, err := ParseGatewayURL(raw); err == nil {
			t.Errorf("ParseGatewayURL(%q) accepted an invalid URL", raw)
		}
	}
}

func TestSameGatewayOrigin(t *testing.T) {
	a, err := ParseGatewayURL("https://gateway.example:443/v1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseGatewayURL("https://gateway.example/other/path")
	if err != nil {
		t.Fatal(err)
	}
	c, err := ParseGatewayURL("https://evil.example/v1")
	if err != nil {
		t.Fatal(err)
	}
	d, err := ParseGatewayURL("http://gateway.example/v1")
	if err != nil {
		t.Fatal(err)
	}
	if !SameGatewayOrigin(a, b) {
		t.Fatal("default HTTPS port must match explicit :443")
	}
	if SameGatewayOrigin(a, c) {
		t.Fatal("different hosts must not share an origin")
	}
	if SameGatewayOrigin(a, d) {
		t.Fatal("different schemes must not share an origin")
	}
	if GatewayOrigin(a) != "https://gateway.example:443" {
		t.Fatalf("GatewayOrigin = %q", GatewayOrigin(a))
	}
}

func TestValidateGatewayOverride(t *testing.T) {
	if _, err := ValidateGatewayOverride("", "https://gateway.example/v1"); err != nil {
		t.Fatalf("no current override: %v", err)
	}
	if _, err := ValidateGatewayOverride("https://gateway.example:443/old", "https://gateway.example/new"); err != nil {
		t.Fatalf("same-origin path change: %v", err)
	}
	if _, err := ValidateGatewayOverride("https://gateway.example", "https://evil.example/v1"); err == nil {
		t.Fatal("cross-origin override must be rejected")
	}
	// A non-empty current value that no longer parses must fail closed instead
	// of skipping the origin comparison.
	if _, err := ValidateGatewayOverride("://bad", "https://gateway.example/v1"); err == nil ||
		!strings.Contains(err.Error(), "stored gateway URL is malformed") {
		t.Fatalf("malformed current override must be rejected, got %v", err)
	}
	if _, err := ValidateGatewayOverride("", "://bad"); err == nil {
		t.Fatal("malformed submitted override must be rejected")
	}
}
