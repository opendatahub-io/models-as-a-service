package api_keys //nolint:testpackage // tests an unexported function

import (
	"cmp"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

func TestEscapeRawAt(t *testing.T) {
	//nolint:gosec // G101: made-up credentials
	tests := []struct{ name, url, want string }{
		{
			name: "encoded credentials",
			url:  "postgresql://us%40er:p%40ss%2f@db.example.com:5432/db",
			want: "postgresql://us%40er:p%40ss%2f@db.example.com:5432/db",
		},
		{
			name: "raw @ in password",
			url:  "postgresql://user:p@ss@db.example.com:5432/db",
			want: "postgresql://user:p%40ss@db.example.com:5432/db",
		},
		{
			name: "raw @ at the end of the password",
			url:  "postgresql://user:pass@@db.example.com/db",
			want: "postgresql://user:pass%40@db.example.com/db",
		},
		{
			name: "raw @ in user",
			url:  "postgresql://user@server:pass@db.example.com:5432/db",
			want: "postgresql://user%40server:pass@db.example.com:5432/db",
		},
		{
			name: "several raw @ and several hosts",
			url:  "postgres://user@server:p@s@s@db-0.example.com:5432,db-1.example.com:5432?sslmode=require",
			want: "postgres://user%40server:p%40s%40s@db-0.example.com:5432,db-1.example.com:5432?sslmode=require",
		},
		{
			name: "raw # and ? in password",
			url:  "postgresql://user:p#a?s@db.example.com:5432/db",
			want: "postgresql://user:p#a?s@db.example.com:5432/db",
		},
		{
			name: "@ in database and query",
			url:  "postgresql://user:pass@db.example.com/d@b?application_name=a@b",
			want: "postgresql://user:pass@db.example.com/d@b?application_name=a@b",
		},
		{
			name: "@ in query without database",
			url:  "postgresql://user:pass@db.example.com?application_name=a@b",
			want: "postgresql://user:pass@db.example.com?application_name=a@b",
		},
		{
			name: "no credentials, several @ in query",
			url:  "postgresql://db.example.com/db?user=a@b@c",
			want: "postgresql://db.example.com/db?user=a@b@c",
		},
		{
			name: "no credentials",
			url:  "postgresql://db.example.com:5432/db?user=user@server",
			want: "postgresql://db.example.com:5432/db?user=user@server",
		},
		{
			name: "raw @ and # in password",
			url:  "postgresql://user@server:P@ss#2026@db.example.com/db",
			want: "postgresql://user%40server:P%40ss#2026@db.example.com/db",
		},
		{
			name: "raw @ and several IPv6 hosts",
			url:  "postgresql://user:p@ss@[::1]:5432,[::2]:5432/db",
			want: "postgresql://user:p%40ss@[::1]:5432,[::2]:5432/db",
		},
		{
			name: "raw ? in password that looks like a port and a user parameter",
			url:  "postgresql://user:2026?user=x@db.example.com/db",
			want: "postgresql://user:2026?user=x@db.example.com/db",
		},
		{
			name: "raw ? in password that looks like a port and a parameter, no database",
			url:  "postgresql://user:2026?a=b@db.example.com",
			want: "postgresql://user:2026?a=b@db.example.com",
		},
		{
			name: "no credentials and no database",
			url:  "postgresql://db.example.com?user=a@b",
			want: "postgresql://db.example.com?user=a%40b",
		},
		{
			name: "no credentials and no database, several @ in user",
			url:  "postgresql://db.example.com?user=a@b@c",
			want: "postgresql://db.example.com?user=a%40b%40c",
		},
		{
			name: "no credentials, @ in another parameter",
			url:  "postgresql://db.example.com?application_name=a@b&user=user&password=pass",
			want: "postgresql://db.example.com?application_name=a%40b&user=user&password=pass",
		},
		{
			name: "no credentials, database in query",
			url:  "postgresql://db.example.com?user=maas@server&password=pw&dbname=maas",
			want: "postgresql://db.example.com?user=maas%40server&password=pw&dbname=maas",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, escapeRawAt(tt.url))
		})
	}
}

type connection struct{ host, user, password, database string }

// libpqReads returns the connection that pgx reads from the URL. Since version 5.11 it has the rules of libpq.
func libpqReads(databaseURL string) connection {
	c, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		return connection{}
	}
	return connection{c.Host, c.User, c.Password, c.Database}
}

// netURLReads returns the connection that pgx read from the URL up to maas-api 3.5.
func netURLReads(databaseURL string) connection {
	u, err := url.Parse(databaseURL)
	if err != nil {
		return connection{}
	}
	password, _ := u.User.Password()
	params := u.Query()
	return connection{
		host:     u.Hostname(),
		user:     cmp.Or(params.Get("user"), u.User.Username()),
		password: cmp.Or(params.Get("password"), password),
		database: cmp.Or(params.Get("dbname"), strings.TrimPrefix(u.Path, "/")),
	}
}

// A URL that libpq or maas-api 3.5 reads as meant has to work.
func FuzzEscapeRawAt(f *testing.F) {
	f.Add("user", "p@ss")
	f.Add("user@server", "p@s@s")
	f.Add("user", "2026?a=b")
	f.Add("user", "2026?user=x")
	f.Add("a@b", "2026?x")
	f.Add("a@b", "p/s")
	f.Add("user", "p@s/s")

	encodeAt := strings.NewReplacer("@", "%40").Replace
	f.Fuzz(func(t *testing.T, user, password string) {
		want := connection{"db.example.com", user, password, "db"}
		// libpq ends the hosts at a '/' or '?' after the first '@', and escapeRawAt follows it.
		_, afterAt, _ := strings.Cut(user+"&"+password, "@")
		value, _, _ := strings.Cut(afterAt, "&")
		hostsEnd := strings.ContainsAny(value, "/?")

		for _, format := range []string{
			"postgresql://%[1]s:%[2]s@db.example.com:5432/db?application_name=a@b",
			"postgresql://%[1]s:%[2]s@db.example.com?dbname=db",
			"postgresql://other:%[2]s@db.example.com?dbname=db&user=%[1]s",
			"postgresql://db.example.com:5432?user=%[1]s&password=%[2]s&dbname=db&application_name=/x",
			"postgresql://db.example.com?application_name=a@b&user=%[1]s&password=%[2]s&dbname=db",
			"postgresql://db.example.com/db?user=%[1]s&password=%[2]s",
		} {
			raw := fmt.Sprintf(format, user, password)
			// pgx is stricter than net/url, for example with a raw space. Only the '@' matters here.
			encoded := fmt.Sprintf(format, encodeAt(user), encodeAt(password))
			workedIn35 := netURLReads(raw) == want && libpqReads(encoded) == want && !hostsEnd

			if workedIn35 || libpqReads(raw) == want {
				assert.Equal(t, want, libpqReads(escapeRawAt(raw)), raw)
			}
		}
	})
}

func TestPostgresStoreFromURL_RawAtNotInError(t *testing.T) {
	_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), "postgresql://maas:pw@s3cret@127.0.0.1:1/maas", "test-tenant")

	require.ErrorContains(t, err, "dial tcp 127.0.0.1:1: connect: connection refused")
	assert.NotContains(t, err.Error(), "s3cret")
}

// Without its malformed parameter such a URL would connect with weaker TLS or to the wrong server.
func TestPostgresStoreFromURL_MalformedParameterDoesNotConnect(t *testing.T) {
	for _, query := range []string{
		"sslmode=verify-full%",
		"sslmode=require%",
		"application_name=my app#1&sslmode=verify-full",
		"sslmode=require&sslrootcert=/ca.crt%",
		"target_session_attrs=standby%",
	} {
		t.Run(query, func(t *testing.T) {
			_, err := NewPostgresStoreFromURL(t.Context(), logger.Development(), "postgresql://maas:p@ss@127.0.0.1:1/maas?"+query, "test-tenant")

			require.ErrorContains(t, err, "failed to parse as URL")
			assert.NotContains(t, err.Error(), "dial")
		})
	}
}
