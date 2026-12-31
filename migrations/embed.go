// Package migrations embeds the versioned SQL migrations so the api binary can
// migrate the database without shipping loose files.
package migrations

import "embed"

// FS holds every *.sql migration in application order.
//
//go:embed *.sql
var FS embed.FS
