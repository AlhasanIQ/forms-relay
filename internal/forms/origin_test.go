package forms

import "testing"

func TestFromSite(t *testing.T) {
	const site = "https://example.com"
	cases := []struct {
		name    string
		origin  string
		referer string
		want    bool
	}{
		// The shape every bot switched to within 12 hours of the same-site
		// check shipping: no Origin, a forged same-site Referer.
		{"forged referer, no origin", "", "https://example.com/contact.html", false},
		{"forged referer carrying our own status param", "", "https://example.com/contact.html?contact=sent", false},
		{"matching origin", "https://example.com", "", true},
		{"matching origin, trailing slash", "https://example.com/", "", true},
		{"origin case differs", "HTTPS://Example.com", "", true},
		{"foreign origin", "https://evil.example", "", false},
		{"foreign origin wins over good referer", "https://evil.example", site + "/contact", false},
		{"foreign referer", "", "https://evil.example/x", false},
		{"neither", "", "", false},
		{"scheme mismatch", "http://example.com", "", false},
		{"subdomain is not the site", "https://www.example.com", "", false},
		{"garbage origin", "null", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := fromSite(c.origin, c.referer, site, false); got != c.want {
				t.Fatalf("fromSite(%q, %q) = %v, want %v", c.origin, c.referer, got, c.want)
			}
		})
	}
}

func TestFromSiteRejectsEmptySiteOrigin(t *testing.T) {
	if fromSite("https://example.com", "", "", false) {
		t.Fatal("an unconfigured site origin must never match")
	}
}

// The fallback is off by default but must still work when switched on, since
// it is the escape hatch if the strict check ever turns a real visitor away.
func TestFromSiteRefererFallbackIsOptIn(t *testing.T) {
	const site = "https://example.com"
	const referer = "https://example.com/contact.html"

	if fromSite("", referer, site, false) {
		t.Fatal("Referer must not be accepted by default")
	}
	if !fromSite("", referer, site, true) {
		t.Fatal("Referer must be accepted when the fallback is enabled")
	}
	// Enabling the fallback must not weaken anything else.
	if fromSite("", "https://evil.example/x", site, true) {
		t.Fatal("a foreign Referer must be rejected even with the fallback on")
	}
}
