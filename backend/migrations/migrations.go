// Package migrations embeds the SQL schema migrations into the binary, so a
// deployed service always carries exactly the schema it was built for.
package migrations

import "embed"

// FS holds every NNNN_name.sql file in this directory.
//
//go:embed *.sql
var FS embed.FS
