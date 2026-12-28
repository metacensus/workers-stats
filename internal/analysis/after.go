package analysis

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/proto"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
)

// after posts the agent's findings as the Analysis, Complete, once the
// gates pass. It holds the plan and rows in the sandbox to the API's, which
// the sandbox cannot rewrite, by their sha256, and has finish read the
// results and the spec and post the findings outside history. Results that
// do not parse, findings Check refuses, a file that differs, and a post
// the API calls invalid are feedback to the agent. Any other error ends the Operant.
func after(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, result *operant.Result[*mcv1.AnalysisUpdateRequest], sandbox *sandboxv1.Handle) error {
	ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{StartToCloseTimeout: time.Minute, RetryPolicy: Bounded})
	var analysis *mcv1.Analysis
	if err := workflow.ExecuteActivity(ctx, ReadAnalysisName, charter).Get(ctx, &analysis); err != nil {
		return Ends(err)
	}
	read := &mcv1.AnalysisSpecGetRequest{TopicId: analysis.GetTopicId(), AnalysisSpecId: analysis.GetAnalysisSpecId(), Revision: analysis.GetSpecRevision()}
	var spec *mcv1.AnalysisSpec
	var rows Staged
	staged := map[string][]byte{}
	var err error
	if workflow.GetVersion(ctx, stageByURLChange, workflow.DefaultVersion, 1) == 1 {
		var d Digests
		if err := workflow.ExecuteActivity(readingRows(ctx), DigestAnalysisName, read).Get(ctx, &d); err != nil {
			return Ends(err)
		}
		if err := holdsStaged(ctx, sandbox, d.Plan, d.Rows); err != nil {
			return err
		}
		if workflow.GetVersion(ctx, resultsByDepositChange, workflow.DefaultVersion, 1) == 1 {
			return finish(ctx, charter, read, result.Output, d.Rows, sandbox)
		}
		rows = d.Rows
		if staged[ResultsFile], err = handle.Get(ctx, sandbox, ResultsFile); err != nil {
			return Ends(err)
		}
		if err := workflow.ExecuteActivity(ctx, ReadNamedSpecName, read, estimateRows(result.Output)).Get(ctx, &spec); err != nil {
			return Ends(err)
		}
	} else {
		if err := workflow.ExecuteActivity(ctx, ReadSpecName, read).Get(ctx, &spec); err != nil {
			return Ends(err)
		}
		plan, err := Plan(spec.GetPlan())
		if err != nil {
			return err
		}
		var data []byte
		if err := workflow.ExecuteActivity(readingRows(ctx), ReadRowsName, spec).Get(ctx, &data); err != nil {
			return Ends(err)
		}
		rows = digest(RowsFile, data)
		for _, path := range []string{PlanFile, RowsFile, ResultsFile} {
			if staged[path], err = handle.Get(ctx, sandbox, path); err != nil {
				return Ends(err)
			}
		}
		want := map[string][]byte{PlanFile: plan, RowsFile: data}
		for _, path := range []string{PlanFile, RowsFile} {
			if !bytes.Equal(staged[path], want[path]) {
				return Feedback(fmt.Sprintf("%s is not the file staged: leave the plan and inputs as they are", path))
			}
		}
	}
	results, err := ParseResults(staged[ResultsFile])
	if err != nil {
		return Feedback(err.Error())
	}
	if err := Check(result.Output, spec, results, readHolds(ctx)); err != nil {
		return Feedback(err.Error())
	}

	post := completed(charter, result.Output, spec, results, rows, workflow.Now(ctx))
	err = workflow.ExecuteActivity(ctx, PostAnalysisName, post).Get(ctx, nil)
	var app *temporal.ApplicationError
	if errors.As(err, &app) && slices.Contains(analysisInvalid, routes.Code(app.Type())) {
		return Feedback(app.Message())
	}
	return Ends(err)
}

// finish has the sandbox deposit the results in the store, and
// FinishAnalysis hold the findings to them and post them, so history holds
// the results' key and digest alone. Its feedback is the agent's, as After's.
func finish(ctx workflow.Context, charter *mcv1.AnalysisGetRequest, read *mcv1.AnalysisSpecGetRequest, out *mcv1.AnalysisUpdateRequest, rows Staged, sandbox *sandboxv1.Handle) error {
	results, err := deposit(ctx, sandbox, ResultsFile)
	if err != nil {
		return Ends(err)
	}
	f := Finish{Rows: rows, Results: results, Holds: readHolds(ctx), Now: workflow.Now(ctx)}
	err = workflow.ExecuteActivity(ctx, FinishAnalysisName, charter, read, out, f).Get(ctx, nil)
	var app *temporal.ApplicationError
	if errors.As(err, &app) && app.Type() == feedbackType {
		return Feedback(app.Message())
	}
	return Ends(err)
}

// readHolds is what Check holds findings to, by the markers of its checks.
func readHolds(ctx workflow.Context) holds {
	h := holds{OwnStep: workflow.GetVersion(ctx, findingsOwnStepChange, workflow.DefaultVersion, 1) == 1}
	h.Narrative = workflow.GetVersion(ctx, findingsNarrativeChange, workflow.DefaultVersion, 1) == 1
	return h
}

// completed is out's findings posted as charter's Analysis, Complete: each
// study estimate by its arm rows, and the receipt of rows and results.
func completed(charter *mcv1.AnalysisGetRequest, out *mcv1.AnalysisUpdateRequest, spec *mcv1.AnalysisSpec, results *Results, rows Staged, now time.Time) *mcv1.AnalysisUpdateRequest {
	post := proto.Clone(out).(*mcv1.AnalysisUpdateRequest)
	post.TopicId, post.AnalysisId, post.Status = charter.GetTopicId(), charter.GetAnalysisId(), mcv1.Analysis_Complete
	byArms(post, spec)
	post.Receipt = Receipt(rows, results, spec.GetRevision(), now)
	return post
}

// estimateRows is the rows the findings' study estimates name, which byArms
// gives their arm rows.
func estimateRows(out *mcv1.AnalysisUpdateRequest) []string {
	var rows []string
	for _, f := range out.GetFindings() {
		for _, e := range slices.Concat(f.GetPooledEstimate().GetRows(), f.GetNotPoolable().GetStudies()) {
			rows = append(rows, e.GetRowId())
		}
	}
	return rows
}

const findingsOwnStepChange = "findings-own-step"

// findingsNarrativeChange gates holding a narrative to the plan's pooling
// method and to each pool step's estimate.
const findingsNarrativeChange = "findings-narrative"

// byArms names each study estimate by its study's arm rows: the API refuses
// one naming row_id under counts, and the agent names studies by rows.csv's
// row_id, the exposed arm row's key, so After fills `from` with the arm
// rows' count cells, which rows.csv does not name. An estimate naming a
// left-out study keeps its row_id, which the API refuses.
func byArms(post *mcv1.AnalysisUpdateRequest, spec *mcv1.AnalysisSpec) {
	studies := map[string]*mcv1.AnalysisComparability_Study{}
	for _, s := range remaining(spec) {
		studies[s.GetExposedRowId()] = s
	}
	counts := spec.GetSelection().GetCounts()
	for _, f := range post.GetFindings() {
		for _, e := range slices.Concat(f.GetPooledEstimate().GetRows(), f.GetNotPoolable().GetStudies()) {
			if s, ok := studies[e.GetRowId()]; ok {
				e.RowId, e.ExposedRowId, e.ComparatorRowId = "", s.GetExposedRowId(), s.GetComparatorRowId()
				e.From = nil
				for _, row := range []string{e.ExposedRowId, e.ComparatorRowId} {
					for _, field := range []string{counts.GetEvents(), counts.GetTotal()} {
						e.From = append(e.From, &mcv1.AnalysisCell{RowId: row, Field: field})
					}
				}
			}
		}
	}
}

// analysisInvalid is the codes of UpdateAnalysis's refusals of the findings
// themselves: 400 analysis_invalid and 422 invalid_content.
var analysisInvalid = []routes.Code{routes.CodeAnalysisInvalid, routes.CodeInvalidContent}

// feedbackType is Feedback's type.
const feedbackType = "FindingsRefused"

// Feedback is why, as a finding the agent answers.
func Feedback(why string) error {
	return temporal.NewNonRetryableApplicationError(why, feedbackType, nil)
}

// Ends makes err one that ends the Operant rather than one the agent
// answers: its text alone, no longer an ApplicationError.
func Ends(err error) error {
	if err == nil {
		return nil
	}
	return errors.New(err.Error())
}
