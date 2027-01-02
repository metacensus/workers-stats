// Command run-chat is the run-chat worker: an operant worker serving the
// run-chat agent alone, on its own queue.
package main

import (
	"go.uber.org/fx"

	"github.com/metacensus/library-agents/lib/workers"
	operantworker "github.com/metacensus/library-agents/lib/workers/operant"
	"github.com/metacensus/workers-stats/internal/providers"
	"github.com/metacensus/workers-stats/internal/runchat"
)

func main() {
	fx.New(workers.Module, operantworker.Module, providers.Module, runchat.Module, fx.Invoke(runchat.Register)).Run()
}
