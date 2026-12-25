package analysis

import (
	"errors"
	"net/http"
	"os"
	"time"

	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/fx"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// Module serves the Operant's activities against METACENSUS_API_URL, with
// the bearer token in METACENSUS_API_TOKEN_FILE.
var Module = fx.Module("analysis",
	fx.Provide(ClientFromEnv, func(c *api.Client) Rows { return ResultRows{API: c} }),
	fx.Invoke(func(w worker.ActivityRegistry, c *api.Client, r Rows) {
		(&Activities{API: c, Rows: r}).Register(w)
	}),
)

// Register registers every workflow the operant worker serves, as the worker
// and the replay test both register them.
func Register(w worker.WorkflowRegistry) {
	RegisterAnalyzer(w, AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython)
	RegisterAnalyzer(w, AnalyzeRName, RSandbox, mcv1.AnalysisSandbox_StatsR)
	operant.Register(w, Answerer(AnswerPythonName, PythonSandbox))
	operant.Register(w, Answerer(AnswerRName, RSandbox))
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
		HTTP:      &http.Client{Timeout: time.Minute},
	}
	if c.BaseURL == "" || c.TokenFile == "" {
		return nil, errors.New("METACENSUS_API_URL and METACENSUS_API_TOKEN_FILE are required")
	}
	return c, nil
}
