// Package runchat is the run-chat agent's workflows: ConverseRun, a member's
// agent session on a run, which answers each of their messages there through
// an AnswerRun Operant, citing the values its reply rests on.
package runchat

import (
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/fx"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/api"
)

// Module serves the run-chat activities against METACENSUS_API_URL, with
// the bearer token in METACENSUS_API_TOKEN_FILE.
var Module = fx.Module("runchat",
	fx.Provide(analysis.ClientFromEnv),
	fx.Invoke(func(w worker.ActivityRegistry, c *api.Client) { (&Activities{API: c}).Register(w) }),
)

// Register registers the workflows the run-chat worker serves.
func Register(w worker.WorkflowRegistry, cfg *config.Config) {
	operant.Register(w, cfg, Answerer())
	w.RegisterWorkflowWithOptions(Converse, workflow.RegisterOptions{Name: ConverseName})
}
