// Package analysis is the stats agent's workflows: AnalyzeTopicPython and
// AnalyzeTopicR, an Operant per sandbox that writes the findings of a
// confirmed analysis spec's plan, run by the sandbox's stats-run, and posts
// them as the member's Analysis; and ConverseSpecPython and ConverseSpecR, a
// spec's agent session, which answers its members' messages through an
// Answerer Operant.
package analysis

import (
	_ "embed"
	"time"

	"go.temporal.io/sdk/workflow"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// The Analyzers' names, one per sandbox, which a starter picks by
// Analysis.sandbox.
const (
	AnalyzePythonName = "AnalyzeTopicPython"
	AnalyzeRName      = "AnalyzeTopicR"
)

// The sandboxes, each holding a stats-run that takes the same plans and
// writes the same results.json.
const (
	PythonSandbox = "stats-python"
	RSandbox      = "stats-r"
)

//go:embed prompt.md
var prompt string

// The gates, in the sandbox: the plan reruns to the same bytes, and the
// rows and plan are the ones staged.
const (
	rerunGate = "rm -rf /tmp/rerun && stats-run /workspace/" + PlanFile + " /workspace/inputs /tmp/rerun && cmp /tmp/rerun/results.json /workspace/" + ResultsFile
	rowsGate  = "cd /workspace && sha256sum -c " + ChecksumsFile
)

// analyzer is an Analyzer's own: its name, its sandbox, and the
// Analysis.sandbox of the analyses it runs.
type analyzer struct {
	name, sandbox string
	kind          mcv1.AnalysisSandbox_Kind
}

// Analyzer is the Operant that writes the findings of an analysis of kind
// in sandbox, its model for the job analyze as models says. Its Charter
// names the analysis, which Prepare reads.
func Analyzer(name, sandbox string, kind mcv1.AnalysisSandbox_Kind, models Models) operant.Operant[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest] {
	a := analyzer{name: name, sandbox: sandbox, kind: kind}
	return operant.Operant[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]{
		Name: name,
		Agent: models.def(AnalyzeJob, agent.Def{
			Sandbox: sandbox,
			Tools:   []agent.Toolset{agent.Command, agent.Filesystem},
			Prompt: agent.Prompt{
				Fixed:   prompt,
				Charter: "Write the findings of analysis {{.AnalysisId}} of topic {{.TopicId}}.",
			},
		}),
		Prepare: a.prepare,
		After:   afterOrFault,
		OneShot: true,
		Conclude: []operant.Stage[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]{{
			Gates: []operant.Gate[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]{
				operant.Command[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]("rerun", rerunGate),
				operant.Command[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]("rows", rowsGate),
			},
		}},
	}
}

// afterOrFault is the Analyzer's After. A one-shot Operant runs it on a quit,
// where the Agent wrote no findings and the handle may be empty, and the
// Analysis posts Failed; the post runs disconnected so a lost lease cannot
// cancel it.
func afterOrFault(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, result *operant.Result[*mcv1.AnalysisUpdateRequest], sandbox *sandboxv1.Handle) error {
	if result.Quit == "" {
		return after(ctx, charter, result, sandbox)
	}
	ctx, _ = workflow.NewDisconnectedContext(ctx)
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	return fault(ctx, charter, result.Quit)
}
