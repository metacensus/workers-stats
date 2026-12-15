package analysis

import (
	"context"
	"fmt"
	"strconv"

	"go.temporal.io/sdk/temporal"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// ResultRows reads each study's row from its paper's results in the
// selection's run, at the selection's schema version: the events and totals
// the selection's counts name, in the study's exposed and comparator arm
// rows.
type ResultRows struct {
	API *api.Client
}

func (r ResultRows) Rows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]Row, error) {
	sel := spec.GetSelection()
	if sel.GetCounts() == nil {
		return nil, temporal.NewNonRetryableApplicationError("stats-run pools from counts; the selection sets none", "RowsNotCounts", nil)
	}
	studies := spec.GetComparability().GetStudies()
	rows := make([]Row, 0, len(studies))
	for _, s := range studies {
		byKey, err := r.paper(ctx, spec.GetTopicId(), sel, s.GetPaperId())
		if err != nil {
			return nil, err
		}
		exposed, err := arm(byKey, s, s.GetExposedRowId(), sel)
		if err != nil {
			return nil, err
		}
		comparator, err := arm(byKey, s, s.GetComparatorRowId(), sel)
		if err != nil {
			return nil, err
		}
		rows = append(rows, Row{
			RowID: studyRowID(s, sel), PaperID: s.GetPaperId(),
			TreatmentEvents: exposed[0], TreatmentTotal: exposed[1],
			ControlEvents: comparator[0], ControlTotal: comparator[1],
		})
	}
	return rows, nil
}

// paper is the rows of a paper's results at the selection's schema version,
// by key.
func (r ResultRows) paper(ctx context.Context, topic string, sel *mcv1.AnalysisSelection, paper string) (map[string][]*mcv1.ResultRow, error) {
	list := &mcv1.ResultList{}
	if err := r.API.Call(ctx, "ListResults", &mcv1.ResultListRequest{TopicId: topic, RunId: sel.GetRunId(), PaperId: paper}, list); err != nil {
		return nil, refused(err)
	}
	byKey := map[string][]*mcv1.ResultRow{}
	for _, summary := range list.GetItems() {
		if summary.GetSchemaVersion() != sel.GetSchemaVersion() {
			continue
		}
		result := &mcv1.Result{}
		if err := r.API.Call(ctx, "GetResult", &mcv1.ResultGetRequest{TopicId: topic, RunId: sel.GetRunId(), ResultId: summary.GetId()}, result); err != nil {
			return nil, refused(err)
		}
		for _, row := range result.GetRows() {
			byKey[row.GetKey()] = append(byKey[row.GetKey()], row)
		}
	}
	return byKey, nil
}

// arm is an arm row's events and total, under the selection's counts.
func arm(byKey map[string][]*mcv1.ResultRow, s *mcv1.AnalysisComparability_Study, key string, sel *mcv1.AnalysisSelection) ([2]uint64, error) {
	var out [2]uint64
	found := byKey[key]
	if len(found) != 1 {
		return out, notStudies("study %s of %s: %d rows %q in run %s at schema %s, not one", studyRowID(s, sel), s.GetPaperId(), len(found), key, sel.GetRunId(), sel.GetSchemaVersion())
	}
	for i, field := range []string{sel.GetCounts().GetEvents(), sel.GetCounts().GetTotal()} {
		n, ok := integer(found[0], field)
		if !ok {
			return out, notStudies("row %s of %s: field %s holds no one non-negative integer", key, s.GetPaperId(), field)
		}
		out[i] = n
	}
	return out, nil
}

// integer is a row's field as one Number or Quantity holding a non-negative
// integer.
func integer(row *mcv1.ResultRow, field string) (uint64, bool) {
	var values []*mcv1.Value
	for _, c := range row.GetCells() {
		if c.GetField() == field {
			values = append(values, c.GetValues()...)
		}
	}
	if len(values) != 1 {
		return 0, false
	}
	var digits string
	switch v := values[0]; v.GetKind() {
	case mcv1.Value_Number:
		digits = v.GetNumber()
	case mcv1.Value_Quantity:
		digits = v.GetQuantity().GetValue()
	default:
		return 0, false
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	return n, err == nil
}

// studyRowID is the key a study's row goes by in rows.csv and results.json:
// its exposed arm row's under counts, else its row's.
func studyRowID(s *mcv1.AnalysisComparability_Study, sel *mcv1.AnalysisSelection) string {
	if sel.GetCounts() != nil {
		return s.GetExposedRowId()
	}
	return s.GetRowId()
}

func notStudies(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "RowsNotStudies", nil)
}
