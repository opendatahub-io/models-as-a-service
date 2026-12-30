package api_keys

import (
	"net/url"
	"strings"
)

// escapeRawAt makes pgx accept a raw '@' in a PostgreSQL URL, as maas-api did up to 3.5. Since version 5.11 pgx takes
// the first '@' before a '/' as the end of the credentials and what follows as the host.
//
// Every '@' in the user and password is percent-encoded. In a URL without credentials that is every '@' there is.
//
// The parameters after the '?' stay as they are. pgx is stricter there too, for example it rejects a raw space.
// Its error names the parameter, and a repair here could drop a TLS setting.
func escapeRawAt(databaseURL string) string {
	// Without credentials the user is a parameter. "maas:2026?a=b@host/db" has credentials, but net/url reads them as
	// a host and port.
	if u, err := url.Parse(databaseURL); err == nil && u.User == nil && u.Path == "" && u.Query().Has("user") {
		return strings.ReplaceAll(databaseURL, "@", "%40")
	}

	scheme, rest, _ := strings.Cut(databaseURL, "://")

	// The credentials end before the first '/', they can contain a '?'. The hosts end at the next '/' or '?'.
	first := strings.IndexAny(rest, "@/")
	if first < 0 || rest[first] == '/' {
		return databaseURL
	}
	hostsEnd := len(rest)
	if i := strings.IndexAny(rest[first:], "/?"); i >= 0 {
		hostsEnd = first + i
	}
	last := strings.LastIndexByte(rest[:hostsEnd], '@')
	return scheme + "://" + strings.ReplaceAll(rest[:last], "@", "%40") + rest[last:]
}
