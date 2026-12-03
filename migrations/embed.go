package migrations

import "embed"

// FS contains all versioned SQL migrations (applied in filename order).
//
//go:embed *.sql
var FS embed.FS
