package analysis

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/library-api/go/server/routes"
	"github.com/metacensus/workers-stats/internal/api"
)

// The activities' names, on the operant worker's queue: the API's and the
// store's credentials and egress stay off the sandbox.
const (
	ReadAnalysisName   = "stats.v1.ReadAnalysis"
	ReadSpecName       = "stats.v1.ReadSpec"
	ReadRowsName       = "stats.v1.ReadRows"
	PostAnalysisName   = "stats.v1.PostAnalysis"
	ListMessagesName   = "stats.v1.ListMessages"
	ReplyName          = "stats.v1.Reply"
	TranscriptName     = "stats.v1.ReadTranscript"
	ReadCellName       = "stats.v1.ReadCell"
	StageAnalysisName  = "stats.v1.StageAnalysis"
	DigestAnalysisName = "stats.v1.DigestAnalysis"
	ReadNamedSpecName  = "stats.v1.ReadNamedSpec"
	StageAnswerName    = "stats.v1.StageAnswer"
	FinishAnalysisName = "stats.v1.FinishAnalysis"
)

// Rows reads the rows a spec revision's remaining studies stand for, one per
// study in the studies' order.
type Rows interface {
	Rows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]Row, error)
}

type Activities struct {
	API   *api.Client
	Rows  Rows
	Store *Store
}

func (a *Activities) Register(w worker.ActivityRegistry) {
	w.RegisterActivityWithOptions(a.ReadAnalysis, activity.RegisterOptions{Name: ReadAnalysisName})
	w.RegisterActivityWithOptions(a.ReadSpec, activity.RegisterOptions{Name: ReadSpecName})
	w.RegisterActivityWithOptions(a.ReadRows, activity.RegisterOptions{Name: ReadRowsName})
	w.RegisterActivityWithOptions(a.PostAnalysis, activity.RegisterOptions{Name: PostAnalysisName})
	w.RegisterActivityWithOptions(a.ListMessages, activity.RegisterOptions{Name: ListMessagesName})
	w.RegisterActivityWithOptions(a.Reply, activity.RegisterOptions{Name: ReplyName})
	w.RegisterActivityWithOptions(a.ReadTranscript, activity.RegisterOptions{Name: TranscriptName})
	w.RegisterActivityWithOptions(a.ReadCell, activity.RegisterOptions{Name: ReadCellName})
	w.RegisterActivityWithOptions(a.StageAnalysis, activity.RegisterOptions{Name: StageAnalysisName})
	w.RegisterActivityWithOptions(a.DigestAnalysis, activity.RegisterOptions{Name: DigestAnalysisName})
	w.RegisterActivityWithOptions(a.ReadNamedSpec, activity.RegisterOptions{Name: ReadNamedSpecName})
	w.RegisterActivityWithOptions(a.StageAnswer, activity.RegisterOptions{Name: StageAnswerName})
	w.RegisterActivityWithOptions(a.FinishAnalysis, activity.RegisterOptions{Name: FinishAnalysisName})
}

func (a *Activities) ReadAnalysis(ctx context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, Refused(a.API.Call(ctx, "GetAnalysis", in, out))
}

func (a *Activities) ReadSpec(ctx context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
	spec := &mcv1.AnalysisSpec{}
	return spec, Refused(a.API.Call(ctx, "GetAnalysisSpec", in, spec))
}

// ReadCell is the row of the run the spec selects that a cell names, with
// that cell alone; a run without the row gives a Result with no rows.
func (a *Activities) ReadCell(ctx context.Context, in *mcv1.AnalysisSpecGetRequest, cell *mcv1.AnalysisCell) (*mcv1.Result, error) {
	spec, err := a.ReadSpec(ctx, in)
	if err != nil {
		return nil, err
	}
	activity.RecordHeartbeat(ctx)
	sel := spec.GetSelection()
	if sel.GetRunId() == "" {
		return nil, temporal.NewNonRetryableApplicationError("the spec selects no run, so it holds no cell", "CellNotRead", nil)
	}
	list := &mcv1.ResultList{}
	if err := a.API.Call(ctx, "ListResults", &mcv1.ResultListRequest{TopicId: in.GetTopicId(), RunId: sel.GetRunId()}, list); err != nil {
		return nil, Refused(err)
	}
	activity.RecordHeartbeat(ctx)
	named := map[string]bool{}
	for _, s := range spec.GetComparability().GetStudies() {
		if slices.Contains([]string{s.GetExposedRowId(), s.GetComparatorRowId(), s.GetRowId()}, cell.GetRowId()) {
			named[s.GetPaperId()] = true
		}
	}
	var first, rest []string
	for _, r := range list.GetItems() {
		switch {
		case r.GetSchemaVersion() != sel.GetSchemaVersion():
		case named[r.GetPaperId()]:
			first = append(first, r.GetId())
		default:
			rest = append(rest, r.GetId())
		}
	}
	for _, id := range slices.Concat(first, rest) {
		result := &mcv1.Result{}
		if err := a.API.Call(ctx, "GetResult", &mcv1.ResultGetRequest{TopicId: in.GetTopicId(), RunId: sel.GetRunId(), ResultId: id}, result); err != nil {
			return nil, Refused(err)
		}
		activity.RecordHeartbeat(ctx)
		for _, row := range result.GetRows() {
			if row.GetKey() == cell.GetRowId() {
				return trimmed(result, row, cell.GetField()), nil
			}
		}
	}
	return &mcv1.Result{}, nil
}

// trimmed is result with row alone, holding field's cell alone, and no
// evidence.
func trimmed(result *mcv1.Result, row *mcv1.ResultRow, field string) *mcv1.Result {
	kept := &mcv1.ResultRow{Entity: row.GetEntity(), Key: row.GetKey(), ParentKey: row.GetParentKey()}
	for _, c := range row.GetCells() {
		if c.GetField() == field {
			kept.Cells = append(kept.Cells, c)
		}
	}
	return &mcv1.Result{Id: result.GetId(), RunId: result.GetRunId(), PaperId: result.GetPaperId(), SchemaVersion: result.GetSchemaVersion(), Rows: []*mcv1.ResultRow{kept}}
}

// ReadRows answers rowsCSV's bytes, held to the size a file Put moves.
func (a *Activities) ReadRows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]byte, error) {
	data, err := a.rowsCSV(ctx, spec)
	if err != nil {
		return nil, err
	}
	if data, err = sized("the table of studies", data); err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error()+". Leave out some studies", "TooLarge", nil)
	}
	return data, nil
}

// StageAnalysis stages analysisFiles' plan and rows, and their checksums.
func (a *Activities) StageAnalysis(ctx context.Context, read *mcv1.AnalysisSpecGetRequest) ([]Staged, error) {
	plan, rows, err := a.analysisFiles(ctx, read)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{PlanFile: plan, RowsFile: rows}
	files[ChecksumsFile] = Checksums(files)
	return a.Store.stage(ctx, files, PlanFile, RowsFile, ChecksumsFile)
}

// DigestAnalysis is analysisFiles' plan and rows as they read now, under no
// key.
func (a *Activities) DigestAnalysis(ctx context.Context, read *mcv1.AnalysisSpecGetRequest) (Digests, error) {
	plan, rows, err := a.analysisFiles(ctx, read)
	if err != nil {
		return Digests{}, err
	}
	return Digests{Plan: digest(PlanFile, plan), Rows: digest(RowsFile, rows)}, nil
}

// analysisFiles is the plan of the spec revision read names, and the rows
// its remaining studies stand for. It refuses the rows as rowsCSV does, a
// plan a change to it fixes as PlanRefused, saying what to change, and a
// spec read back at another revision or a plan it cannot write as faults.
func (a *Activities) analysisFiles(ctx context.Context, read *mcv1.AnalysisSpecGetRequest) (plan, rows []byte, err error) {
	spec, err := a.ReadSpec(ctx, read)
	if err != nil {
		return nil, nil, err
	}
	if spec.GetRevision() != read.GetRevision() {
		return nil, nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("read spec revision %d, not the analysis's %d", spec.GetRevision(), read.GetRevision()), "SpecMisread", nil)
	}
	plan, err = Plan(spec.GetPlan())
	if errors.Is(err, errOtherInput) || errors.Is(err, errTooLarge) {
		return nil, nil, temporal.NewNonRetryableApplicationError(err.Error()+". Ask the agent to fix it", "PlanRefused", nil)
	}
	if err != nil {
		return nil, nil, temporal.NewNonRetryableApplicationError(err.Error(), "PlanUnwritten", nil)
	}
	rows, err = a.rowsCSV(ctx, spec)
	return plan, rows, err
}

// ReadNamedSpec is the spec revision read names as After holds findings to
// it: of its studies, only the remaining ones whose exposed arm rows names,
// and no exclusion or overlap, so it is the size of the findings and not of
// the spec.
func (a *Activities) ReadNamedSpec(ctx context.Context, read *mcv1.AnalysisSpecGetRequest, rows []string) (*mcv1.AnalysisSpec, error) {
	spec, err := a.ReadSpec(ctx, read)
	if err != nil {
		return nil, err
	}
	named := map[string]bool{}
	for _, r := range rows {
		named[r] = true
	}
	studies := slices.DeleteFunc(remaining(spec), func(s *mcv1.AnalysisComparability_Study) bool { return !named[s.GetExposedRowId()] })
	spec.Comparability = &mcv1.AnalysisComparability{Studies: studies}
	return spec, nil
}

// Finish is what FinishAnalysis holds findings to beyond the spec: the rows
// staged, the results deposited, what Check holds, and the time of the fit.
type Finish struct {
	Rows    Staged    `json:"rows"`
	Results Staged    `json:"results"`
	Holds   holds     `json:"holds"`
	Now     time.Time `json:"now"`
}

// maxResultsBytes caps the results FinishAnalysis reads into memory.
const maxResultsBytes = 64 << 20

// FinishAnalysis does with the results in the store what After does with
// results it holds: it holds out's findings to them and to the spec revision
// read names, as ReadNamedSpec reads it, and posts them as charter's
// Analysis, Complete. Results over maxResultsBytes or that do not parse,
// findings Check refuses, and a post the API calls invalid are Feedback.
func (a *Activities) FinishAnalysis(ctx context.Context, charter *mcv1.AnalysisGetRequest, read *mcv1.AnalysisSpecGetRequest, out *mcv1.AnalysisUpdateRequest, f Finish) error {
	if f.Results.Size > maxResultsBytes {
		return Feedback(fmt.Sprintf("%s is %d bytes, over the %d an analysis's results can hold", ResultsFile, f.Results.Size, maxResultsBytes))
	}
	data, err := a.Store.get(ctx, f.Results)
	if err != nil {
		return err
	}
	results, err := ParseResults(data)
	if err != nil {
		return Feedback(err.Error())
	}
	spec, err := a.ReadNamedSpec(ctx, read, estimateRows(out))
	if err != nil {
		return err
	}
	if err := Check(out, spec, results, f.Holds); err != nil {
		return Feedback(err.Error())
	}
	_, err = a.PostAnalysis(ctx, completed(charter, out, spec, results, f.Rows, f.Now))
	var app *temporal.ApplicationError
	if errors.As(err, &app) && slices.Contains(analysisInvalid, routes.Code(app.Type())) {
		return Feedback(app.Message())
	}
	return err
}

// StageAnswer stages the latest revision of the spec charter names, and the
// newest of its conversation's messages that fit in a file.
func (a *Activities) StageAnswer(ctx context.Context, charter *mcv1.AnalysisChatMessageListRequest) ([]Staged, error) {
	spec, err := a.ReadSpec(ctx, &mcv1.AnalysisSpecGetRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()})
	if err != nil {
		return nil, err
	}
	specData, err := Pretty(spec)
	if err != nil {
		return nil, err
	}
	messages, err := a.ReadTranscript(ctx, &mcv1.AnalysisChatMessageListRequest{TopicId: charter.GetTopicId(), AnalysisSpecId: charter.GetAnalysisSpecId()})
	if err != nil {
		return nil, err
	}
	return a.Store.stage(ctx, map[string][]byte{SpecFile: specData, MessagesFile: messages}, SpecFile, MessagesFile)
}

// rowsCSV is RowsFile's bytes: each remaining study's row, and no other.
func (a *Activities) rowsCSV(ctx context.Context, spec *mcv1.AnalysisSpec) ([]byte, error) {
	studies := remaining(spec)
	switch {
	case len(spec.GetComparability().GetStudies()) == 0:
		return nil, notStudies("the spec names no study. Choose the studies to combine")
	case len(studies) == 0:
		return nil, notStudies("no study remains: every study the spec names is left out. Keep the studies to combine")
	case len(spec.GetPlan()) == 0:
		return nil, notStudies("the plan has no steps. Ask the agent to propose a plan")
	}
	papers := map[string]bool{}
	for _, s := range studies {
		if papers[s.GetPaperId()] {
			return nil, notStudies("the spec names more than one study of %s, and an analysis combines one per paper. Keep one of them", s.GetPaperId())
		}
		papers[s.GetPaperId()] = true
	}
	if err := planNamesLeftOut(spec); err != nil {
		return nil, notStudies("%v", err)
	}
	rows, err := a.Rows.Rows(ctx, spec)
	if err != nil {
		return nil, err
	}
	if len(rows) != len(studies) {
		return nil, misread("%d rows for %d studies", len(rows), len(studies))
	}
	for i, s := range studies {
		if rows[i].RowID != s.GetExposedRowId() || rows[i].PaperID != s.GetPaperId() {
			return nil, misread("row %d is %s of %s, not study %s of %s", i, rows[i].RowID, rows[i].PaperID, s.GetExposedRowId(), s.GetPaperId())
		}
	}
	return RowsCSV(rows)
}

// misread refuses rows that are not the studies asked for.
func misread(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "RowsMisread", nil)
}

func (a *Activities) PostAnalysis(ctx context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, Refused(a.API.Call(ctx, "UpdateAnalysis", in, out))
}

// ListMessages reads a spec's conversation after in.after, oldest first.
func (a *Activities) ListMessages(ctx context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
	out := &mcv1.AnalysisChatMessageList{}
	return out, Refused(a.API.Call(ctx, "ListAnalysisChatMessages", in, out))
}

// Reply posts the agent's message to a spec's conversation. Its inReplyTo
// lets the API store one Agent message per member message, so any failure but
// a refusal retries. A first attempt's 409 already_exists is a refusal: an
// earlier message, a failure note among them, holds the key. A retry can be
// refused for a reply that already landed, as already_exists or checked
// against a spec revised since, so a retried refusal first looks for it.
func (a *Activities) Reply(ctx context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
	out := &mcv1.AnalysisChatMessage{}
	err := a.API.Call(ctx, "ReplyAnalysisChatMessage", in, out)
	if err == nil {
		return out, nil
	}
	var app *temporal.ApplicationError
	if !errors.As(Refused(err), &app) {
		return out, err
	}
	if activity.GetInfo(ctx).Attempt > 1 && in.GetInReplyTo() > 0 {
		if landed := a.landed(ctx, in); landed != nil {
			return landed, nil
		}
	}
	return out, app
}

// landed is the Agent message holding in's inReplyTo and text, nil when none
// is read.
func (a *Activities) landed(ctx context.Context, in *mcv1.AnalysisChatMessageReplyRequest) *mcv1.AnalysisChatMessage {
	list, err := a.ListMessages(ctx, &mcv1.AnalysisChatMessageListRequest{TopicId: in.GetTopicId(), AnalysisSpecId: in.GetAnalysisSpecId()})
	if err != nil {
		return nil
	}
	for _, m := range list.GetItems() {
		if m.GetRole() == mcv1.AnalysisChatMessage_Agent && m.GetInReplyTo() == in.GetInReplyTo() && m.GetText() == in.GetText() {
			return m
		}
	}
	return nil
}

// Refused makes a refusal non-retryable, typed by its code; a timeout, a
// rate limit, a 401 while the token file rotates, and any other error retry.
func Refused(err error) error {
	var e *api.Error
	if errors.As(err, &e) && e.Status >= http.StatusBadRequest && e.Status < http.StatusInternalServerError &&
		e.Status != http.StatusRequestTimeout && e.Status != http.StatusTooManyRequests && e.Status != http.StatusUnauthorized {
		return temporal.NewNonRetryableApplicationError(e.Error(), e.Code, nil)
	}
	return err
}

// ReadTranscript answers MessagesFile's bytes: the newest of the
// conversation's messages that fit in a file. The whole list stays in the
// activity, which may be past what a workflow's payload carries.
func (a *Activities) ReadTranscript(ctx context.Context, in *mcv1.AnalysisChatMessageListRequest) ([]byte, error) {
	list, err := a.ListMessages(ctx, in)
	if err != nil {
		return nil, err
	}
	return newest(list)
}
