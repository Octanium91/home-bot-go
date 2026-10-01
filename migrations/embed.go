// Package migrations embeds the goose SQL migrations so the binary can
// migrate the database on start-up without shipping the .sql files.
package migrations

import "embed"

// FS contains every *.sql migration in this directory.
//
//go:embed *.sql
var FS embed.FS
