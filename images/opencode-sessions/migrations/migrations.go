package migrations

import _ "embed"

//go:embed 001_initial.sql
var initial string

//go:embed 002_durable_operations.sql
var durableOperations string

//go:embed 003_native_responses.sql
var nativeResponses string

//go:embed 004_notifications.sql
var notificationState string
//go:embed 005_primary_catalog.sql
var primaryCatalog string

//go:embed 006_primary_catalog_projects.sql
var primaryCatalogProjects string

//go:embed 007_delete_confirmed.sql
var deleteConfirmed string

var Initial = initial + "\n" + durableOperations + "\n" + nativeResponses + "\n" + notificationState + "\n" + primaryCatalog + "\n" + primaryCatalogProjects + "\n" + deleteConfirmed
// PrimaryCatalog backfills existing worker projections and stages future catalog changes.
var PrimaryCatalog = primaryCatalog

