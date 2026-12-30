package api_keys //nolint:testpackage // tests an unexported function

import (
	"testing"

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
			name: "raw @ and # in password",
			url:  "postgresql://user@server:P@ss#2026@db.example.com/db",
			want: "postgresql://user%40server:P%40ss#2026@db.example.com/db",
		},
		{
			name: "raw ? in password that looks like a port and parameters",
			url:  "postgresql://user:2026?a=b@db.example.com/db",
			want: "postgresql://user:2026?a=b@db.example.com/db",
		},
		{
			name: "raw @ and several IPv6 hosts",
			url:  "postgresql://user:p@ss@[::1]:5432,[::2]:5432/db",
			want: "postgresql://user:p%40ss@[::1]:5432,[::2]:5432/db",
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
			name: "no credentials and no database",
			url:  "postgresql://db.example.com?user=a@b",
			want: "postgresql://db.example.com?user=a%40b",
		},
		{
			name: "raw @ in password and user in query",
			url:  "postgresql://user:p@ss@db.example.com?user=other",
			want: "postgresql://user:p%40ss@db.example.com?user=other",
		},
		{
			name: "no credentials and no database, several @ in query",
			url:  "postgresql://db.example.com:5432?password=p@s@s&user=user@server&dbname=db",
			want: "postgresql://db.example.com:5432?password=p%40s%40s&user=user%40server&dbname=db",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, escapeRawAt(tt.url))
		})
	}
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
