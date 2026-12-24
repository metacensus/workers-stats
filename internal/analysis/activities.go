package analysis

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/worker"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// The activities' names, on the operant worker's queue: the API's
// credential and egress stay off the sandbox.
const (
	ReadAnalysisName = "stats.v1.ReadAnalysis"
	ReadSpecName     = "stats.v1.ReadSpec"
	ReadRowsName     = "stats.v1.ReadRows"
	PostAnalysisName = "stats.v1.PostAnalysis"
	ListMessagesName = "stats.v1.ListMessages"
	ReplyName        = "stats.v1.Reply"
	TranscriptName   = "stats.v1.ReadTranscript"
	ReadCellName     = "stats.v1.ReadCell"
)

// Rows reads the rows a spec revision's remaining studies stand for, one per
// study in the studies' order.
type Rows interface {
	Rows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]Row, error)
}

type Activities struct {
	API  *api.Client
	Rows Rows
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
}

func (a *Activities) ReadAnalysis(ctx context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, refused(a.API.Call(ctx, "GetAnalysis", in, out))
}

func (a *Activities) ReadSpec(ctx context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
	spec := &mcv1.AnalysisSpec{}
	return spec, refused(a.API.Call(ctx, "GetAnalysisSpec", in, spec))
}

// ReadCell reads one cell of the run the spec's latest revision selects, at
// its schema version: the first result holding the cell's row, read after the
// papers of the studies that name that row, with that row and only that
// cell. A run that holds no such row gives a Result with no rows.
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
		return nil, refused(err)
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
			return nil, refused(err)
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

// ReadRows answers RowsFile's bytes: each remaining study's row, and no other.
func (a *Activities) ReadRows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]byte, error) {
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
	data, err := RowsCSV(rows)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error()+". Leave out some studies", "TooLarge", nil)
	}
	return data, nil
}

// misread refuses rows that are not the studies asked for.
func misread(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "RowsMisread", nil)
}

func (a *Activities) PostAnalysis(ctx context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, refused(a.API.Call(ctx, "UpdateAnalysis", in, out))
}

// ListMessages reads a spec's conversation after in.after, oldest first.
func (a *Activities) ListMessages(ctx context.Context, in *mcv1.AnalysisChatMessageListRequest) (*mcv1.AnalysisChatMessageList, error) {
	out := &mcv1.AnalysisChatMessageList{}
	return out, refused(a.API.Call(ctx, "ListAnalysisChatMessages", in, out))
}

// Reply posts the agent's message to a spec's conversation, at most once: a
// reply posted twice is seen twice. Only a failure that proves nothing was
// written retries; a refusal is non-retryable, typed by its code, and any
// other failure non-retryable as Ambiguous. An activity timeout, a worker
// killed mid-call, is the one failure it cannot see: Temporal retries it,
// though the call may have written.
func (a *Activities) Reply(ctx context.Context, in *mcv1.AnalysisChatMessageReplyRequest) (*mcv1.AnalysisChatMessage, error) {
	out := &mcv1.AnalysisChatMessage{}
	err := a.API.Call(ctx, "ReplyAnalysisChatMessage", in, out)
	if err == nil || unwritten(err) {
		return out, err
	}
	var app *temporal.ApplicationError
	if errors.As(refused(err), &app) {
		return out, app
	}
	return out, temporal.NewNonRetryableApplicationError(err.Error(), "Ambiguous", nil)
}

// refused makes a refusal non-retryable, typed by its code; a timeout, a
// rate limit, a 401 while the token file rotates, and any other error retry.
func refused(err error) error {
	var e *api.Error
	if errors.As(err, &e) && e.Status >= http.StatusBadRequest && e.Status < http.StatusInternalServerError &&
		e.Status != http.StatusRequestTimeout && e.Status != http.StatusTooManyRequests && e.Status != http.StatusUnauthorized {
		return temporal.NewNonRetryableApplicationError(e.Error(), e.Code, nil)
	}
	return err
}

// unwritten reports whether err proves the API wrote nothing: a request never
// sent, a connection never made, a 401 or a rate limit. A 503 unavailable
// does not: it covers a commit whose outcome is unknown.
func unwritten(err error) bool {
	var e *api.Error
	if errors.As(err, &e) {
		return e.Status == http.StatusUnauthorized || e.Status == http.StatusTooManyRequests
	}
	var op *net.OpError
	return errors.Is(err, api.ErrUnsent) || errors.As(err, &op) && op.Op == "dial"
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
