package analysis

import (
	"context"
	"errors"
	"fmt"
	"net/http"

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
)

// Rows reads the rows a spec revision's studies stand for, one per study in
// the studies' order.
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
}

// ReadAnalysis reads the analysis a Charter names.
func (a *Activities) ReadAnalysis(ctx context.Context, in *mcv1.AnalysisGetRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, refused(a.API.Call(ctx, "GetAnalysis", in, out))
}

// ReadSpec reads the spec at the revision the analysis runs from.
func (a *Activities) ReadSpec(ctx context.Context, in *mcv1.AnalysisSpecGetRequest) (*mcv1.AnalysisSpec, error) {
	spec := &mcv1.AnalysisSpec{}
	return spec, refused(a.API.Call(ctx, "GetAnalysisSpec", in, spec))
}

// ReadRows answers RowsFile's bytes: each study's row, and no other.
func (a *Activities) ReadRows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]byte, error) {
	rows, err := a.Rows.Rows(ctx, spec)
	if err != nil {
		return nil, err
	}
	studies := spec.GetComparability().GetStudies()
	if len(rows) != len(studies) {
		return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("%d rows for %d studies", len(rows), len(studies)), "RowsNotStudies", nil)
	}
	for i, s := range studies {
		if rows[i].RowID != s.GetRowId() || rows[i].PaperID != s.GetPaperId() {
			return nil, temporal.NewNonRetryableApplicationError(fmt.Sprintf("row %d is %s of %s, not study %s of %s", i, rows[i].RowID, rows[i].PaperID, s.GetRowId(), s.GetPaperId()), "RowsNotStudies", nil)
		}
	}
	data, err := RowsCSV(rows)
	if err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), "TooLarge", nil)
	}
	return data, nil
}

// PostAnalysis posts the run's findings or its failure.
func (a *Activities) PostAnalysis(ctx context.Context, in *mcv1.AnalysisUpdateRequest) (*mcv1.Analysis, error) {
	out := &mcv1.Analysis{}
	return out, refused(a.API.Call(ctx, "UpdateAnalysis", in, out))
}

// refused makes a refusal non-retryable, typed by its code; any other error
// retries.
func refused(err error) error {
	var e *api.Error
	if errors.As(err, &e) && e.Status >= http.StatusBadRequest && e.Status < http.StatusInternalServerError {
		return temporal.NewNonRetryableApplicationError(e.Error(), e.Code, nil)
	}
	return err
}

// unserved is Rows until the contract serves a run's rows: it refuses every
// read.
type unserved struct{}

func (unserved) Rows(context.Context, *mcv1.AnalysisSpec) ([]Row, error) {
	return nil, temporal.NewNonRetryableApplicationError("the API serves no route for a run's rows yet", "RowsUnserved", nil)
}
