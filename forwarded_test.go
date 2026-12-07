package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseTrustedProxies(t *testing.T) {
	valid := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"10.0.0.0/8", 1},
		{"10.0.0.0/8, 192.168.0.0/16", 2},
		{"10.1.2.3", 1}, // bare IP becomes /32
		{"::1", 1},      // bare IPv6
		{"  10.0.0.0/8 ", 1},
	}
	for _, c := range valid {
		got, err := parseTrustedProxies(c.in)
		if err != nil {
			t.Errorf("parseTrustedProxies(%q) error: %v", c.in, err)
			continue
		}
		if len(got) != c.want {
			t.Errorf("parseTrustedProxies(%q) = %d prefixes, want %d", c.in, len(got), c.want)
		}
	}

	for _, in := range []string{"not-an-ip", "10.0.0.0/33", "10.0.0.0/abc"} {
		if _, err := parseTrustedProxies(in); err == nil {
			t.Errorf("parseTrustedProxies(%q) should fail", in)
		}
	}
}

func TestSanitizeForwardedHeaders(t *testing.T) {
	trusted := defaultTrustedProxies()

	cases := []struct {
		name       string
		remoteAddr string
		xff        string
		extra      map[string]string
		wantXFF    string
		gone       []string
	}{
		{
			name:       "direct client cannot spoof",
			remoteAddr: "203.0.113.5:1234",
			xff:        "1.2.3.4",
			extra: map[string]string{
				"X-Real-IP":         "1.2.3.4",
				"X-Forwarded-Proto": "https",
				"X-Forwarded-Host":  "evil.example",
				"Forwarded":         "for=1.2.3.4",
				"X-Original-URL":    "/admin",
				"X-Rewrite-URL":     "/admin",
			},
			wantXFF: "203.0.113.5",
			gone: []string{
				"Forwarded", "X-Original-URL", "X-Rewrite-URL",
				"X-Forwarded-Proto", "X-Forwarded-Host",
			},
		},
		{
			name:       "trusted proxy with overwritten header",
			remoteAddr: "10.0.0.142:5555",
			xff:        "203.0.113.9",
			wantXFF:    "203.0.113.9",
		},
		{
			name:       "forged left-most entry is ignored",
			remoteAddr: "10.0.0.142:5555",
			xff:        "1.2.3.4, 203.0.113.9",
			wantXFF:    "203.0.113.9",
		},
		{
			name:       "chain of trusted proxies",
			remoteAddr: "10.0.0.142:5555",
			xff:        "203.0.113.9, 10.0.0.7",
			wantXFF:    "203.0.113.9",
		},
		{
			name:       "trusted proxy without xff falls back to peer",
			remoteAddr: "10.0.0.142:5555",
			wantXFF:    "10.0.0.142",
		},
		{
			name:       "invalid entries are skipped",
			remoteAddr: "10.0.0.142:5555",
			xff:        "unknown, , 203.0.113.9",
			wantXFF:    "203.0.113.9",
		},
		{
			name:       "entry with port",
			remoteAddr: "10.0.0.142:5555",
			xff:        "203.0.113.9:8080",
			wantXFF:    "203.0.113.9",
		},
		{
			name:       "ipv6 client",
			remoteAddr: "[2001:db8::7]:443",
			xff:        "192.0.2.1",
			wantXFF:    "2001:db8::7",
		},
		{
			name:       "ipv6 trusted peer",
			remoteAddr: "[fe80::1]:443",
			xff:        "2001:db8::9",
			wantXFF:    "2001:db8::9",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/inbox", nil)
			r.RemoteAddr = c.remoteAddr
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			for k, v := range c.extra {
				r.Header.Set(k, v)
			}

			sanitizeForwardedHeaders(r, trusted)

			if got := r.Header.Get("X-Forwarded-For"); got != c.wantXFF {
				t.Errorf("X-Forwarded-For = %q, want %q", got, c.wantXFF)
			}
			if got := r.Header.Get("X-Real-IP"); got != c.wantXFF {
				t.Errorf("X-Real-IP = %q, want %q", got, c.wantXFF)
			}
			for _, h := range c.gone {
				if v := r.Header.Get(h); v != "" {
					t.Errorf("%s should be removed, got %q", h, v)
				}
			}
		})
	}
}

func TestSanitizeForwardedHeaders_NoTrustedProxies(t *testing.T) {
	// With an empty trust list even a private peer is treated as untrusted.
	r := httptest.NewRequest(http.MethodPost, "/inbox", nil)
	r.RemoteAddr = "10.0.0.142:5555"
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.Header.Set("X-Forwarded-Proto", "https")

	sanitizeForwardedHeaders(r, nil)

	if got := r.Header.Get("X-Forwarded-For"); got != "10.0.0.142" {
		t.Errorf("X-Forwarded-For = %q, want %q", got, "10.0.0.142")
	}
	if got := r.Header.Get("X-Forwarded-Proto"); got != "" {
		t.Errorf("X-Forwarded-Proto should be removed, got %q", got)
	}
}
