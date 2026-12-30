package api_keys

import "strings"

// encodeCredentials percent-encodes every '@' in the user and password of a PostgreSQL URL. The rest of the URL
// stays the same.
//
// Up to 3.5 maas-api accepted a raw '@' there. Since version 5.11 pgx takes the first '@' as the end of the
// credentials and the rest of the password as the host.
//
// The parameters after the '?' stay as they are. pgx is stricter there too, for example it rejects a raw space.
// Its error names the parameter, and a repair here could drop a TLS setting.
func encodeCredentials(databaseURL string) string {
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
