package migrations

import _ "embed"

// Initial creates the coordinator's projection and lifecycle schema.
//
//go:embed 001_initial.sql
var Initial string
