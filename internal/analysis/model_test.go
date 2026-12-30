package analysis

import (
	"testing"

	"github.com/stretchr/testify/require"

	agent "github.com/metacensus/library-agents/lib/agent/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestModelsFromEnv(t *testing.T) {
	tests := []struct {
		name, config            string
		wantProvider, wantModel string
	}{
		{name: "success - a worker with MODEL_CONFIG unset keeps the pinned model", wantProvider: PinnedProvider, wantModel: PinnedModel},
		{name: "success - a worker with MODEL_CONFIG set pins none, so the config chooses", config: "file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("MODEL_CONFIG", tt.config)
			models := ModelsFromEnv()

			defs := map[string]agent.Def{
				AnalyzeJob:    Analyzer(AnalyzePythonName, PythonSandbox, mcv1.AnalysisSandbox_StatsPython, models).Agent,
				AnswerSpecJob: Answerer(AnswerPythonName, PythonSandbox, models).Agent,
			}
			for job, def := range defs {
				require.NoError(t, def.Validate(), job)
				require.Equal(t, agent.Job{Type: job}, def.Job)
				require.Equal(t, tt.wantProvider, def.Provider, job)
				require.Equal(t, tt.wantModel, def.Model, job)
			}
		})
	}
}
