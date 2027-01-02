// Command operant is the operant worker.
package main

import (
	"go.uber.org/fx"

	"github.com/metacensus/library-agents/lib/workers"
	operantworker "github.com/metacensus/library-agents/lib/workers/operant"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/providers"
)

func main() {
	fx.New(workers.Module, operantworker.Module, providers.Module, analysis.Module, fx.Invoke(analysis.Register)).Run()
}
