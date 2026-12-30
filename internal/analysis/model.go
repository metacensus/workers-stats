package analysis

import (
	"os"

	agent "github.com/metacensus/library-agents/lib/agent/v1"
)

// The jobs the worker's definitions name, which a model config maps to models.
const (
	AnalyzeJob    = "analyze"
	AnswerSpecJob = "answer-spec"
)

// The model a definition pins where the worker reads no model config.
const (
	PinnedProvider = "anthropic"
	PinnedModel    = "claude-opus-5-5"
)

// Models is how the worker's definitions come by their model, decided once at
// its start. The library records each run's job and model, so a run replays
// as it was recorded whichever a replaying worker decided.
type Models struct {
	// Chosen is whether the worker reads a model config, which then chooses
	// each definition's model for its job.
	Chosen bool
}

// ModelsFromEnv is the worker's: chosen where MODEL_CONFIG is set, as the
// library reads a config only there.
func ModelsFromEnv() Models {
	return Models{Chosen: os.Getenv("MODEL_CONFIG") != ""}
}

// def is d naming job, pinned to PinnedProvider and PinnedModel unless the
// worker's model config chooses.
func (m Models) def(job string, d agent.Def) agent.Def {
	d.Job = agent.Job{Type: job}
	if !m.Chosen {
		d.Provider, d.Model = PinnedProvider, PinnedModel
	}
	return d
}
