package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/config"
	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/logger"
)

func terminationLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "termination-log")
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	return path
}

func TestExitCode_WritesOnlyTheReason(t *testing.T) {
	const detail = `ALTER TABLE api_keys failed for user "maas" on db.example.com`
	cause := errors.New(detail)
	tests := []struct {
		name   string
		err    error
		reason string
	}{
		{
			name:   "database Secret",
			err:    fmt.Errorf("%w: %w", errDatabaseConfig, cause),
			reason: "the maas-db-config Secret could not be read or has no valid database URL",
		},
		{
			name:   "configuration",
			err:    fmt.Errorf("%w: %w", errInvalidConfig, cause),
			reason: "the configuration is invalid, see the log of the container",
		},
		{
			name:   "schema migration",
			err:    fmt.Errorf("%w: %w", errStore, fmt.Errorf("%w: %w", api_keys.ErrSchemaMigration, cause)),
			reason: "the database schema could not be applied, see the log of the container",
		},
		{
			name:   "database connection",
			err:    fmt.Errorf("%w: %w", errStore, cause),
			reason: "the connection to the database failed, see the log of the container",
		},
		{
			name:   "anything else",
			err:    cause,
			reason: "maas-api stopped with an error, see the log of the container",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := terminationLog(t)
			var stderr strings.Builder

			assert.Equal(t, 1, exitCode(tt.err, &stderr, path))

			written, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.reason, string(written))
			assert.Equal(t, "error: "+tt.err.Error()+"\n", stderr.String())
		})
	}
}

func TestExitCode_ReasonOfAFailedStart(t *testing.T) {
	dbSecret := func(databaseURL string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "maas-db-config", Namespace: "infra"},
			Data:       map[string][]byte{"DB_CONNECTION_URL": []byte(databaseURL)},
		}
	}
	tests := []struct {
		name   string
		start  func(ctx context.Context) error
		reason string
	}{
		{
			name: "no database Secret",
			start: func(ctx context.Context) error {
				return completeConfig(ctx, &config.Config{Namespace: "infra"}, fake.NewClientset())
			},
			reason: "the maas-db-config Secret could not be read or has no valid database URL",
		},
		{
			name: "invalid configuration",
			start: func(ctx context.Context) error {
				return completeConfig(ctx, &config.Config{Namespace: "infra", LogFormat: "unknown"},
					fake.NewClientset(dbSecret("postgres://maas@db.example.com/maas")))
			},
			reason: "the configuration is invalid, see the log of the container",
		},
		{
			name: "unreachable database",
			start: func(ctx context.Context) error {
				_, err := initStore(ctx, logger.Development(), &config.Config{
					DBConnectionURL: "postgres://maas@127.0.0.1:1/maas?sslmode=disable&connect_timeout=1",
				})
				return err
			},
			reason: "the connection to the database failed, see the log of the container",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := terminationLog(t)

			assert.Equal(t, 1, exitCode(tt.start(t.Context()), io.Discard, path))

			written, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tt.reason, string(written))
		})
	}
}

func TestExitCode_NoErrorLeavesTheReasonEmpty(t *testing.T) {
	path := terminationLog(t)
	var stderr strings.Builder

	assert.Zero(t, exitCode(nil, &stderr, path))

	written, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, written)
	assert.Empty(t, stderr.String())
}

func TestExitCode_TerminationLogNotWritable(t *testing.T) {
	t.Run("missing outside Kubernetes", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "termination-log")
		var stderr strings.Builder

		assert.Equal(t, 1, exitCode(errors.New("boom"), &stderr, path))

		assert.Equal(t, "error: boom\n", stderr.String())
		assert.NoFileExists(t, path)
	})
	t.Run("write fails", func(t *testing.T) {
		var stderr strings.Builder

		assert.Equal(t, 1, exitCode(errors.New("boom"), &stderr, t.TempDir()))

		assert.True(t, strings.HasPrefix(stderr.String(), "error: boom\n"), stderr.String())
		assert.Contains(t, stderr.String(), "failed to write the termination log")
	})
}
