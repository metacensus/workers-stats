package analysis

import (
	"go.temporal.io/sdk/workflow"

	"github.com/metacensus/workers-stats/stats/fixtures"
)

// ListCallsName is the workflow that answers the stats library's calls: calls.json as the sandboxes read it.
const ListCallsName = "stats.v1.ListCalls"

// ListCalls runs no activity and returns the embedded calls.json.
func ListCalls(workflow.Context) ([]byte, error) { return fixtures.Calls, nil }
