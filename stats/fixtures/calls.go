// Package fixtures holds calls.json, the stats library's calls, as the sandboxes and the operant worker read it.
package fixtures

import _ "embed"

// Calls is calls.json, the list `stats-run --calls` prints.
//
//go:embed calls.json
var Calls []byte
