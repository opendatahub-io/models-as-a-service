// Package schema provides embedded database schema definition files.
// These can be used by the application and e2e tests.
//
// An interrupted migration is applied again at the next start, also when PostgreSQL has completed it.
// A second run of a file must change neither the schema nor the data, and a file must not end its transaction.
package schema

import "embed"

//go:embed *.sql
var FS embed.FS
