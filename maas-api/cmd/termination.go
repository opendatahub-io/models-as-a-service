package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/opendatahub-io/models-as-a-service/maas-api/internal/api_keys"
)

// terminationLogPath is mounted writable by the kubelet, also with a read-only root filesystem.
const terminationLogPath = "/dev/termination-log"

var (
	errDatabaseConfig = errors.New("failed to load database URLs")
	errInvalidConfig  = errors.New("configuration validation failed")
	errStore          = errors.New("failed to initialize token store")
)

// exitCode reports err and returns the exit code of the process. The error goes to stderr only.
// The termination log gets the reason, which maas-controller shows in the status of the tenant.
func exitCode(err error, stderr io.Writer, terminationLog string) int {
	if err == nil {
		return 0
	}
	fmt.Fprintf(stderr, "error: %v\n", err)
	// Outside Kubernetes the file doesn't exist, and nothing reads the reason.
	if err := writeExisting(terminationLog, exitReason(err)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "failed to write the termination log: %v\n", err)
	}
	return 1
}

// exitReason returns a fixed sentence and never the text of err, which can contain SQL, users
// and hosts.
func exitReason(err error) string {
	switch {
	case errors.Is(err, errDatabaseConfig):
		return "the maas-db-config Secret could not be read or has no valid database URL"
	case errors.Is(err, errInvalidConfig):
		return "the configuration is invalid, see the log of the container"
	case errors.Is(err, api_keys.ErrSchemaMigration):
		return "the database schema could not be applied, see the log of the container"
	case errors.Is(err, errStore):
		return "the connection to the database failed, see the log of the container"
	default:
		return "maas-api stopped with an error, see the log of the container"
	}
}

func writeExisting(path, text string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Close())
}
