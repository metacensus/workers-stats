package analysis

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

// ResultRows reads the rows from the selection's run's results, at its
// schema version.
type ResultRows struct {
	API *api.Client
}

// readingRows is ReadRows' options: it reads every remaining study's results,
// heartbeating after each call, which may take the API client's whole minute.
func readingRows(ctx workflow.Context) workflow.Context {
	opts := workflow.GetActivityOptions(ctx)
	opts.StartToCloseTimeout, opts.HeartbeatTimeout, opts.RetryPolicy = 5*time.Minute, 2*time.Minute, bounded
	return workflow.WithActivityOptions(ctx, opts)
}

// remaining is the studies a spec combines: those whose paper it neither
// excludes nor drops for an overlap. Its studies may still list either.
func remaining(spec *mcv1.AnalysisSpec) []*mcv1.AnalysisComparability_Study {
	c := spec.GetComparability()
	leftOut := map[string]bool{}
	for _, e := range c.GetExclusions() {
		leftOut[e.GetPaperId()] = true
	}
	for _, o := range c.GetOverlaps() {
		leftOut[o.GetDroppedPaperId()] = true
	}
	return slices.DeleteFunc(slices.Clone(c.GetStudies()), func(s *mcv1.AnalysisComparability_Study) bool { return leftOut[s.GetPaperId()] })
}

// planNamesLeftOut refuses a plan step that marks a left-out study's row as
// not poolable.
func planNamesLeftOut(spec *mcv1.AnalysisSpec) error {
	papers := map[string]string{}
	for _, s := range spec.GetComparability().GetStudies() {
		papers[s.GetExposedRowId()] = s.GetPaperId()
	}
	for _, s := range remaining(spec) {
		delete(papers, s.GetExposedRowId())
	}
	for _, step := range spec.GetPlan() {
		if step.GetCall() != "not_poolable" {
			continue
		}
		for _, p := range step.GetParams() {
			if paper, leftOut := papers[p.GetValue()]; leftOut && p.GetName() == "row" {
				return fmt.Errorf("step %s of the plan marks row %s as not poolable, but the spec leaves out its study, %s. Remove the mark, or keep the study", step.GetStep(), p.GetValue(), paper)
			}
		}
	}
	return nil
}

func (r ResultRows) Rows(ctx context.Context, spec *mcv1.AnalysisSpec) ([]Row, error) {
	sel := spec.GetSelection()
	if c := sel.GetCounts(); c.GetEvents() == "" || c.GetTotal() == "" {
		return nil, temporal.NewNonRetryableApplicationError("an analysis pools from counts, and the selection sets none. Choose the fields that hold the events and the total", "RowsNotCounts", nil)
	}
	if err := agrees(spec); err != nil {
		return nil, temporal.NewNonRetryableApplicationError(err.Error(), "SpecRefused", nil)
	}
	list := &mcv1.ResultList{}
	if err := r.API.Call(ctx, "ListResults", &mcv1.ResultListRequest{TopicId: spec.GetTopicId(), RunId: sel.GetRunId()}, list); err != nil {
		return nil, refused(err)
	}
	activity.RecordHeartbeat(ctx)
	results := map[string][]string{}
	for _, s := range list.GetItems() {
		if s.GetSchemaVersion() == sel.GetSchemaVersion() {
			results[s.GetPaperId()] = append(results[s.GetPaperId()], s.GetId())
		}
	}
	papers := map[string]map[string][]*mcv1.ResultRow{}
	fit := &fitting{sel: sel}
	studies := remaining(spec)
	rows := make([]Row, 0, len(studies))
	for _, s := range studies {
		byKey, read := papers[s.GetPaperId()]
		if !read {
			byKey = map[string][]*mcv1.ResultRow{}
			for _, id := range results[s.GetPaperId()] {
				result := &mcv1.Result{}
				if err := r.API.Call(ctx, "GetResult", &mcv1.ResultGetRequest{TopicId: spec.GetTopicId(), RunId: sel.GetRunId(), ResultId: id}, result); err != nil {
					return nil, refused(err)
				}
				activity.RecordHeartbeat(ctx)
				for _, row := range result.GetRows() {
					byKey[row.GetKey()] = append(byKey[row.GetKey()], row)
				}
			}
			papers[s.GetPaperId()] = byKey
		}
		row := Row{RowID: s.GetExposedRowId(), PaperID: s.GetPaperId()}
		var err error
		if row.TreatmentEvents, row.TreatmentTotal, err = arm(byKey, "exposed", s.GetExposedRowId(), s.GetPaperId(), fit); err != nil {
			return nil, err
		}
		if row.ControlEvents, row.ControlTotal, err = arm(byKey, "comparator", s.GetComparatorRowId(), s.GetPaperId(), fit); err != nil {
			return nil, err
		}
		if exp, cmp := byKey[s.GetExposedRowId()][0], byKey[s.GetComparatorRowId()][0]; exp.GetParentKey() != cmp.GetParentKey() {
			return nil, notStudies("the arms of %s, rows %s and %s, have different parents. Choose two rows under one parent for the study", s.GetPaperId(), exp.GetKey(), cmp.GetKey())
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func arm(byKey map[string][]*mcv1.ResultRow, label, key, paper string, fit *fitting) (events, total uint64, err error) {
	sel, found := fit.sel, byKey[key]
	if len(found) != 1 {
		return 0, 0, notStudies("the %s arm of %s is row %s, which the run's results at schema version %s hold %d times, not once. Choose another row for the study", label, paper, key, sel.GetSchemaVersion(), len(found))
	}
	if err = fit.fits(byKey, found[0], label, paper); err != nil {
		return 0, 0, err
	}
	counts := sel.GetCounts()
	if events, err = integer(found[0], counts.GetEvents(), paper, sel.GetIncludeDerived()); err != nil {
		return 0, 0, err
	}
	if total, err = integer(found[0], counts.GetTotal(), paper, sel.GetIncludeDerived()); err != nil {
		return 0, 0, err
	}
	if total == 0 || events > total {
		return 0, 0, notStudies("row %s of %s: %s is not positive and at least %s. Choose other fields, or leave the study out", key, paper, counts.GetTotal(), counts.GetEvents())
	}
	return events, total, nil
}

// integer is a row's field as one Number, or one Quantity of scale count
// printed as its value; without derived, one the paper reports, read from
// ResultCell.evidence_keys, empty for a computed value: the one signal of
// derivation a worker bound to an Analysis can read.
func integer(row *mcv1.ResultRow, field, paper string, derived bool) (uint64, error) {
	refuse := func(why string) (uint64, error) {
		return 0, notStudies("row %s of %s: field %s %s", row.GetKey(), paper, field, why)
	}
	const notInteger = "is not one non-negative integer. Choose another field or row, or leave the study out"
	var cells []*mcv1.ResultCell
	for _, c := range row.GetCells() {
		if c.GetField() == field {
			cells = append(cells, c)
		}
	}
	if len(cells) != 1 || len(cells[0].GetValues()) != 1 {
		return refuse(notInteger)
	}
	if !derived && len(cells[0].GetEvidenceKeys()) == 0 {
		return refuse("is derived, and the selection keeps reported values only. Include derived values, or leave the study out")
	}
	v := cells[0].GetValues()[0]
	switch v.GetKind() {
	case mcv1.Value_Number:
		if n, err := strconv.ParseUint(v.GetNumber(), 10, 64); err == nil {
			return n, nil
		}
	case mcv1.Value_Quantity:
		q := v.GetQuantity()
		n, err := strconv.ParseUint(q.GetValue(), 10, 64)
		printed, perr := strconv.ParseUint(strings.ReplaceAll(strings.TrimSpace(q.GetAsPrinted()), ",", ""), 10, 64)
		if err == nil && perr == nil && printed == n && q.GetScale() == "count" && q.GetLower() == nil && q.GetUpper() == nil {
			return n, nil
		}
	}
	return refuse(notInteger)
}

func notStudies(format string, args ...any) error {
	return temporal.NewNonRetryableApplicationError(fmt.Sprintf(format, args...), "RowsNotStudies", nil)
}
