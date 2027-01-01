package analysis

import (
	"errors"
	"os"
	"time"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/fx"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	"github.com/metacensus/library-agents/lib/workers/config"
	"github.com/metacensus/library-api/go/kit"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// Module serves the Operant's activities against METACENSUS_API_URL, with
// the bearer token in METACENSUS_API_TOKEN_FILE, and sandbox.v1.Grant beside
// them, staging files in the store GrantsFromEnv names, and provides the
// definitions' Models from MODEL_CONFIG.
var Module = fx.Module("analysis",
	fx.Provide(ClientFromEnv, GrantsFromEnv, ModelsFromEnv, func(c *api.Client) Rows { return ResultRows{API: c} }),
	fx.Invoke(func(w worker.ActivityRegistry, c *api.Client, r Rows, g *grant.S3) {
		sandboxv1.RegisterGrantsActivities(w, g)
		(&Activities{API: c, Rows: r, Store: &Store{Grants: g}}).Register(w)
	}),
)

// Register registers every workflow the operant worker serves, their models
// as models says, as the worker and the replay test both register them.
func Register(w worker.WorkflowRegistry, cfg *config.Config, models Models) {
	RegisterAnalyzer(w, cfg, AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython, models)
	RegisterAnalyzer(w, cfg, AnalyzeRName, RSandbox, mcv1.AnalysisSandbox_StatsR, models)
	operant.Register(w, cfg, Answerer(AnswerPythonName, PythonSandbox, models))
	operant.Register(w, cfg, Answerer(AnswerRName, RSandbox, models))
	Conversation{Name: ConversePythonName, Answerer: AnswerPythonName}.Register(w)
	Conversation{Name: ConverseRName, Answerer: AnswerRName}.Register(w)
	w.RegisterWorkflowWithOptions(ListCalls, workflow.RegisterOptions{Name: ListCallsName})
}

// ClientFromEnv is the API client METACENSUS_API_URL and
// METACENSUS_API_TOKEN_FILE configure.
func ClientFromEnv() (*api.Client, error) {
	c := &api.Client{
		BaseURL:   os.Getenv("METACENSUS_API_URL"),
		TokenFile: os.Getenv("METACENSUS_API_TOKEN_FILE"),
		HTTP:      kit.NewClient(time.Minute),
	}
	if c.BaseURL == "" || c.TokenFile == "" {
		return nil, errors.New("METACENSUS_API_URL and METACENSUS_API_TOKEN_FILE are required")
	}
	return c, nil
}
