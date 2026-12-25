package analysis

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	// errorTail is how much of stats-run's output a log line and the agent's
	// feedback keep: its end.
	errorTail = 4 << 10
	// postedMax is the most of a message a member reads, and reasonMax the
	// most of it that is stats-run's.
	postedMax, reasonMax = 1 << 10, 400

	// notTheSpec is what a member reads of a failure no change of theirs fixes.
	notTheSpec = "the stats worker failed, and no change to the spec fixes it. Start the analysis again, and report it if it fails again"

	// spentWhy is what a member reads of an analysis the agent's spent budget stopped.
	spentWhy = "the stats agent's budget is spent for now. Start the analysis again later"

	// refusedWhy is what a member reads of an analysis whose findings the model declined to write.
	refusedWhy = "the model declined to write this analysis's findings. Rewording the spec's question or plan may help; starting it again as it is will not"
)

// specFaults is the types of ReadRows' and StageAnalysis' refusals a change
// to the spec fixes, whose messages say which. Any other refusal is a fault.
var specFaults = []string{"RowsNotStudies", "RowsNotCounts", "SpecRefused", "TooLarge", "PlanRefused"}

// prepare stages the analysis's confirmed spec revision in a new sandbox,
// its plan and the rows its studies stand for, and runs the plan. The files
// go through the store, so the rows' bytes stay out of history. A plan or
// rows the run cannot use, and a plan the runner refuses, post the Analysis
// Failed with what to change, and end the Operant; so does a fault, which
// says it is none of the member's.
func (a analyzer) prepare(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	var analysis *mcv1.Analysis
	if err := workflow.ExecuteActivity(ctx, ReadAnalysisName, charter).Get(ctx, &analysis); err != nil {
		return err
	}
	if analysis.GetSandbox() != a.kind {
		return fault(ctx, charter, fmt.Sprintf("%s runs in %s, not %s", a.name, a.sandbox, analysis.GetSandbox()))
	}
	// Revision 0 reads the latest, which no member confirmed.
	if analysis.GetSpecRevision() == 0 {
		return fault(ctx, charter, "the analysis names no spec revision")
	}
	read := &mcv1.AnalysisSpecGetRequest{TopicId: analysis.GetTopicId(), AnalysisSpecId: analysis.GetAnalysisSpecId(), Revision: analysis.GetSpecRevision()}
	if workflow.GetVersion(ctx, stageByURLChange, workflow.DefaultVersion, 1) == 1 {
		var staged []Staged
		if err := workflow.ExecuteActivity(readingRows(ctx), StageAnalysisName, read).Get(ctx, &staged); err != nil {
			return refused(ctx, charter, err)
		}
		if err := fetch(ctx, sandbox, staged); err != nil {
			return err
		}
	} else {
		var spec *mcv1.AnalysisSpec
		if err := workflow.ExecuteActivity(ctx, ReadSpecName, read).Get(ctx, &spec); err != nil {
			return err
		}
		if spec.GetRevision() != analysis.GetSpecRevision() {
			return fault(ctx, charter, fmt.Sprintf("read spec revision %d, not the analysis's %d", spec.GetRevision(), analysis.GetSpecRevision()))
		}
		plan, err := Plan(spec.GetPlan())
		if err != nil {
			// Only a refusal a change to the plan fixes is the member's.
			if errors.Is(err, errOtherInput) || errors.Is(err, errTooLarge) {
				return fail(ctx, charter, err.Error()+". Ask the agent to fix it")
			}
			return fault(ctx, charter, err.Error())
		}
		var rows []byte
		if err := workflow.ExecuteActivity(readingRows(ctx), ReadRowsName, spec).Get(ctx, &rows); err != nil {
			return refused(ctx, charter, err)
		}
		files := map[string][]byte{PlanFile: plan, RowsFile: rows}
		files[ChecksumsFile] = Checksums(files)
		for _, path := range []string{PlanFile, RowsFile, ChecksumsFile} {
			if err := handle.Put(ctx, sandbox, path, files[path]); err != nil {
				return err
			}
		}
	}
	exit, err := handle.Run(ctx, sandbox, runPlan, runPlanTimeout)
	if err != nil {
		return err
	}
	if exit.State.GetStatus() == execdv1.Status_STATUS_EXITED && exit.State.GetExit() == 0 {
		return nil
	}
	if why, ok := refusedStep(exit); ok {
		return fail(ctx, charter, why)
	}
	return fault(ctx, charter, fmt.Sprintf("stats-run ended %v: %s", exit.State, tail(masked(exit.Output))))
}

// refused posts a refusal of the spec or its rows Failed, saying what to
// change where a change to the spec fixes it, and as a fault where none
// does; any other error is the Operant's.
func refused(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, err error) error {
	var app *temporal.ApplicationError
	if errors.As(err, &app) && app.NonRetryable() {
		if slices.Contains(specFaults, app.Type()) {
			return fail(ctx, charter, app.Message())
		}
		return fault(ctx, charter, app.Message())
	}
	return err
}

// stepRefusal is the line stats-run ends on when a step cannot run, naming
// the step by its key, or by its place when its key is the fault.
var stepRefusal = regexp.MustCompile(`(?m)^stats-run: (?:step '([^']+)'|plan\[(\d+)\])(.*)$`)

// refusedStep is what a member reads when stats-run refuses a step.
func refusedStep(exit *handle.Exit) (string, bool) {
	line := stepRefusal.FindStringSubmatch(exit.Output)
	if exit.State.GetStatus() != execdv1.Status_STATUS_EXITED || exit.State.GetExit() != 1 || line == nil {
		return "", false
	}
	step := line[1]
	if at, err := strconv.Atoi(line[2]); err == nil {
		step = fmt.Sprintf("number %d", at+1)
	}
	why := fmt.Sprintf("step %s of the plan can't run: %s", step, strings.Trim(line[3], ".: "))
	return head(why, reasonMax) + ". Ask the agent to fix it", true
}

// quoted is what stats-run quotes on a line: the ids and values it read, a
// backslash-escaped quote inside one belonging to it. A quote it cannot close
// reaches to the end of its line, so a malformed value is masked whole.
var quoted = regexp.MustCompile(`(?m)'(?:[^'\\\n]|\\.|\\$)*(?:'|$)|"(?:[^"\\\n]|\\.|\\$)*(?:"|$)`)

// masked is stats-run's output without what it quotes, for the worker's log.
func masked(output string) string { return quoted.ReplaceAllString(output, "'…'") }

// fault logs a failure the member cannot fix, and fails the Analysis saying so.
func fault(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, detail string) error {
	workflow.GetLogger(ctx).Error("analysis failed on a fault no member can fix", "analysisId", charter.GetAnalysisId(), "detail", detail)
	return fail(ctx, charter, notTheSpec)
}

// fail posts the Analysis Failed with why, and ends the Operant with it.
func fail(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, why string) error {
	why = head(why, postedMax)
	post := &mcv1.AnalysisUpdateRequest{TopicId: charter.GetTopicId(), AnalysisId: charter.GetAnalysisId(), Status: mcv1.Analysis_Failed, Error: why}
	if err := workflow.ExecuteActivity(ctx, PostAnalysisName, post).Get(ctx, nil); err != nil {
		return err
	}
	return temporal.NewNonRetryableApplicationError(why, "AnalysisFailed", nil)
}

func head(s string, most int) string {
	if len(s) <= most {
		return s
	}
	for !utf8.RuneStart(s[most]) {
		most--
	}
	return s[:most] + "…"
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
