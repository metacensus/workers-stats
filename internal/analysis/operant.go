// Package analysis is the stats agent's workflows: AnalyzeTopicPython, an
// Operant that writes the findings of a confirmed analysis spec's plan, run
// by stats-run in a stats-python sandbox, and posts them as the member's
// Analysis; and ConverseSpecPython and ConverseSpecR, a spec's agent session,
// which answers its members' messages through an Answerer Operant.
package analysis

import (
	_ "embed"

	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// Name is the workflow's, which a starter picks by Analysis.sandbox. Its
// Charter names the analysis, which Prepare reads.
const Name = "AnalyzeTopicPython"

//go:embed prompt.md
var prompt string

// The gates, in the sandbox: the plan reruns to the same bytes, and the
// rows and plan are the ones staged.
const (
	rerunGate = "rm -rf /tmp/rerun && stats-run /workspace/" + PlanFile + " /workspace/inputs /tmp/rerun && cmp /tmp/rerun/results.json /workspace/" + ResultsFile
	rowsGate  = "cd /workspace && sha256sum -c " + ChecksumsFile
)

// RunnerSandbox is the sandbox that holds stats-run.
const RunnerSandbox = "stats-python"

func Operant() operant.Operant[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest] {
	return operant.Operant[*mcv1.AnalysisGetRequest, *mcv1.AnalysisUpdateRequest]{
		Name: Name,
		Agent: agent.Def{
			Provider: "anthropic",
			Model:    "claude-opus-5-5",
			Sandbox:  RunnerSandbox,
			Tools:    []agent.Toolset{agent.Command, agent.Filesystem},
			Prompt: agent.Prompt{
				Fixed:   prompt,
				Charter: "Write the findings of analysis {{.AnalysisId}} of topic {{.TopicId}}.",
			},
		},
		Prepare: prepare,
		After:   after,
		Gates: []operant.Gate[*mcv1.AnalysisGetRequest]{
			operant.Command[*mcv1.AnalysisGetRequest]("rerun", rerunGate),
			operant.Command[*mcv1.AnalysisGetRequest]("rows", rowsGate),
		},
	}
}
