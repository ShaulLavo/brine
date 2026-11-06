package drop

import "strings"

// Visit is already-classified request metadata plus the staged actual response.
// Adapters must supply authorization and status before the first header flush.
// Content means an actual drop-content handler, never a management endpoint.
// Fetch metadata and bot markers are not proof of a human and can be forged.
type Visit struct {
	Method, Path                                                  string
	FetchMode, FetchDest, FetchSite                               string
	Purpose, SecPurpose, UserAgent                                string
	Status                                                        int
	Content, Authorized, Upgrade, FailedColdStart, HeadersFlushed bool
}

func (v Visit) Qualifies() bool {
	if !v.Content || !v.Authorized || v.Method != "GET" || v.Status < 200 || v.Status >= 300 {
		return false
	}
	if v.Upgrade || v.FailedColdStart || v.HeadersFlushed {
		return false
	}
	if v.FetchMode != "navigate" || v.FetchDest != "document" || !validFetchSite(v.FetchSite) {
		return false
	}
	if !strings.HasPrefix(v.Path, "/") || v.Path == "/.brine" || strings.HasPrefix(v.Path, "/.brine/") {
		return false
	}
	return !speculative(v.Purpose) && !speculative(v.SecPurpose) && !knownBot(v.UserAgent)
}

func validFetchSite(site string) bool {
	switch site {
	case "none", "same-origin", "same-site", "cross-site":
		return true
	default:
		return false
	}
}

func speculative(purpose string) bool {
	if len(purpose) > 1024 {
		return true
	}
	tokens := strings.FieldsFunc(strings.ToLower(purpose), func(r rune) bool { return r == ' ' || r == '\t' || r == ';' || r == ',' })
	for _, token := range tokens {
		if token == "prefetch" || token == "prerender" {
			return true
		}
	}
	return false
}

func knownBot(agent string) bool {
	if len(agent) > 2048 {
		return true
	}
	agent = strings.ToLower(agent)
	for _, marker := range []string{"bot", "spider", "crawler", "slurp", "preview", "curl/", "wget/"} {
		if strings.Contains(agent, marker) {
			return true
		}
	}
	return false
}
