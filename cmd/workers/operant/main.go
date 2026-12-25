// Command operant is the operant worker.
package main

import (
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.uber.org/fx"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers"
	operantworker "github.com/metacensus/library-agents/lib/workers/operant"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
)

func main() {
	fx.New(workers.Module, operantworker.Module, analysis.Module, fx.Invoke(register)).Run()
}

func register(w worker.WorkflowRegistry) {
	analysis.RegisterAnalyzer(w, analysis.AnalyzePythonName, analysis.PythonSandbox, mcv1.AnalysisSandbox_StatsPython)
	analysis.RegisterAnalyzer(w, analysis.AnalyzeRName, analysis.RSandbox, mcv1.AnalysisSandbox_StatsR)
	operant.Register(w, analysis.Answerer(analysis.AnswerPythonName, analysis.PythonSandbox))
	operant.Register(w, analysis.Answerer(analysis.AnswerRName, analysis.RSandbox))
	analysis.Conversation{Name: analysis.ConversePythonName, Answerer: analysis.AnswerPythonName}.Register(w)
	analysis.Conversation{Name: analysis.ConverseRName, Answerer: analysis.AnswerRName}.Register(w)
	w.RegisterWorkflowWithOptions(analysis.ListCalls, workflow.RegisterOptions{Name: analysis.ListCallsName})
}
