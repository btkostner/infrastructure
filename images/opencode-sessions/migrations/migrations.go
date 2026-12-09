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

// Initial creates the coordinator's projection and lifecycle schema, then upgrades it.

var Initial = initial + "\n" + durableOperations + "\n" + nativeResponses + "\n" + notificationState
