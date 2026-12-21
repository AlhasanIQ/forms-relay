package forms

import "strings"

// originOf reduces a URL to its scheme://host form, which is what an Origin
// header carries and what FORMS_SITES configures. Returns "" if v is not an
// absolute URL with both parts.
func originOf(v string) string {
	v = strings.TrimSpace(v)
	scheme, rest, ok := strings.Cut(v, "://")
	if !ok || scheme == "" || rest == "" {
		return ""
	}
	host, _, _ := strings.Cut(rest, "/")
	if host == "" {
		return ""
	}
	return strings.ToLower(scheme) + "://" + strings.ToLower(host)
}

// fromSite reports whether a submission proves it was posted from siteOrigin's
// own pages.
//
// Browsers attach Origin to every POST, including plain no-JS form
// submissions, so Origin is the signal. Referer was once accepted as a
// fallback, as insurance for a browser that might omit Origin on a same-origin
// post. In production no browser ever used that path, and within twelve hours
// of the check shipping, bots had stopped sending bare POSTs and started
// forging a same-site Referer instead. The insurance only ever paid out to the
// people it was meant to stop, so it is off by default.
//
// allowReferer restores it without a code change, because the cost of being
// wrong about a browser is a rejected lead.
func fromSite(origin, referer, siteOrigin string, allowReferer bool) bool {
	if siteOrigin == "" {
		return false
	}
	if o := originOf(origin); o != "" {
		return o == strings.ToLower(siteOrigin)
	}
	if allowReferer {
		if r := originOf(referer); r != "" {
			return r == strings.ToLower(siteOrigin)
		}
	}
	return false
}
