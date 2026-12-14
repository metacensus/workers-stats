// Command operant is the operant worker: CallModel and AnalyzeTopicPython,
// with its activities, on the operant queue.
package main

import (
	"go.temporal.io/sdk/worker"
	"go.uber.org/fx"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers"
	operantworker "github.com/metacensus/library-agents/lib/workers/operant"
	"github.com/metacensus/workers-stats/internal/analysis"
)

func main() {
	fx.New(workers.Module, operantworker.Module, analysis.Module, fx.Invoke(register)).Run()
}

func register(w worker.WorkflowRegistry) {
	operant.Register(w, analysis.Operant())
}
