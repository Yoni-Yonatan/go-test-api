package migrations

import "embed"

// FS holds embedded SQL migration scripts so deployments and tests remain self-contained.
//
//go:embed *.up.sql
var FS embed.FS
