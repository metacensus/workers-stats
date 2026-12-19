package analysis

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

const (
	// runPlan writes the results the agent reads and the rerun gate compares.
	runPlan        = "stats-run /workspace/" + PlanFile + " /workspace/inputs /workspace/" + OutDir
	runPlanTimeout = 10 * time.Minute
	// errorTail is how much of stats-run's output a failure keeps: its end.
	errorTail = 4 << 10
)

// prepare stages the analysis's confirmed spec revision in a new sandbox,
// its plan and the rows its studies stand for, and runs the plan. A plan or
// rows the run cannot use, and a plan the runner refuses, post the Analysis
// Failed and end the Operant.
func (a analyzer) prepare(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: bounded})
	var analysis *mcv1.Analysis
	if err := workflow.ExecuteActivity(ctx, ReadAnalysisName, charter).Get(ctx, &analysis); err != nil {
		return err
	}
	if analysis.GetSandbox() != a.kind {
		return fail(ctx, charter, fmt.Sprintf("%s runs in %s, not %s", a.name, a.sandbox, analysis.GetSandbox()))
	}
	// Revision 0 reads the latest, which no member confirmed.
	if analysis.GetSpecRevision() == 0 {
		return fail(ctx, charter, "the analysis names no spec revision")
	}
	var spec *mcv1.AnalysisSpec
	read := &mcv1.AnalysisSpecGetRequest{TopicId: analysis.GetTopicId(), AnalysisSpecId: analysis.GetAnalysisSpecId(), Revision: analysis.GetSpecRevision()}
	if err := workflow.ExecuteActivity(ctx, ReadSpecName, read).Get(ctx, &spec); err != nil {
		return err
	}
	if spec.GetRevision() != analysis.GetSpecRevision() {
		return fail(ctx, charter, fmt.Sprintf("read spec revision %d, not the analysis's %d", spec.GetRevision(), analysis.GetSpecRevision()))
	}
	plan, err := Plan(spec.GetPlan())
	if err != nil {
		return fail(ctx, charter, err.Error())
	}
	var rows []byte
	if err := workflow.ExecuteActivity(readingRows(ctx), ReadRowsName, spec, charter.GetAnalysisId()).Get(ctx, &rows); err != nil {
		var app *temporal.ApplicationError
		if errors.As(err, &app) && app.NonRetryable() {
			return fail(ctx, charter, app.Message())
		}
		return err
	}

	files := map[string][]byte{PlanFile: plan, RowsFile: rows}
	files[ChecksumsFile] = Checksums(files)
	for _, path := range []string{PlanFile, RowsFile, ChecksumsFile} {
		if err := handle.Put(ctx, sandbox, path, files[path]); err != nil {
			return err
		}
	}
	exit, err := handle.Run(ctx, sandbox, runPlan, runPlanTimeout)
	if err != nil {
		return err
	}
	if exit.State.GetStatus() != execdv1.Status_STATUS_EXITED || exit.State.GetExit() != 0 {
		return fail(ctx, charter, "stats-run refused the plan:\n"+tail(exit.Output))
	}
	return nil
}

// fail posts the Analysis Failed with why, and ends the Operant with it.
func fail(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, why string) error {
	post := &mcv1.AnalysisUpdateRequest{TopicId: charter.GetTopicId(), AnalysisId: charter.GetAnalysisId(), Status: mcv1.Analysis_Failed, Error: why}
	if err := workflow.ExecuteActivity(ctx, PostAnalysisName, post).Get(ctx, nil); err != nil {
		return err
	}
	return temporal.NewNonRetryableApplicationError(why, "AnalysisFailed", nil)
}

func tail(output string) string {
	if len(output) <= errorTail {
		return output
	}
	cut := len(output) - errorTail
	for cut < len(output) && !utf8.RuneStart(output[cut]) {
		cut++
	}
	return "…" + output[cut:]
}
