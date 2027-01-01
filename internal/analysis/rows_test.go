package analysis

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

func number(s string) *mcv1.Value { return &mcv1.Value{Kind: mcv1.Value_Number, Number: s} }

func quantity(printed, value string) *mcv1.Value {
	return &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{AsPrinted: printed, Scale: "count", Value: value}}
}

// terms is a field's cell holding vocabulary entries.
func terms(field string, ids ...string) *mcv1.ResultCell {
	cell := &mcv1.ResultCell{Field: field, EvidenceKeys: []string{"e1"}}
	for _, id := range ids {
		cell.Values = append(cell.Values, &mcv1.Value{Kind: mcv1.Value_Term, Term: &mcv1.ValueTerm{Id: id}})
	}
	return cell
}

func keepIn(field string, values ...string) *mcv1.AnalysisFilter {
	return &mcv1.AnalysisFilter{Field: field, Operator: mcv1.AnalysisFilter_In, Values: values}
}

func keepNotIn(field string, values ...string) *mcv1.AnalysisFilter {
	return &mcv1.AnalysisFilter{Field: field, Operator: mcv1.AnalysisFilter_NotIn, Values: values}
}

// filtered adds a filter to a spec's selection.
func filtered(f *mcv1.AnalysisFilter) func(*mcv1.AnalysisSpec) {
	return func(s *mcv1.AnalysisSpec) { s.Selection.Filters = append(s.Selection.Filters, f) }
}

// effectSizes is a plan of one effect_sizes step, computing measure.
func effectSizes(measure string) []*mcv1.AnalysisStep {
	return []*mcv1.AnalysisStep{{Step: "s1", Call: "effect_sizes", Params: []*mcv1.AnalysisStep_Param{
		{Name: "input", Value: rowsInput}, {Name: "measure", Value: measure},
	}}}
}

// marked is a plan of the risk ratio with a step marking every row not
// poolable for reason.
func marked(reason string) []*mcv1.AnalysisStep {
	return append(effectSizes("risk_ratio"), &mcv1.AnalysisStep{Step: "s2", Call: "not_poolable", Params: []*mcv1.AnalysisStep_Param{
		{Name: "effect_sizes", Value: "s1"}, {Name: "reason", Value: reason},
	}})
}

// studyRow is a parent row, holding the outcome its arms share.
func studyRow(key, outcome string) *mcv1.ResultRow {
	return &mcv1.ResultRow{Entity: "study", Key: key, Cells: []*mcv1.ResultCell{terms("outcome", outcome)}}
}

func armRow(key, parent, group string, events, total *mcv1.Value) *mcv1.ResultRow {
	return &mcv1.ResultRow{Entity: "arm", Key: key, ParentKey: parent, Cells: []*mcv1.ResultCell{
		{Field: "n_events", Values: []*mcv1.Value{events}, EvidenceKeys: []string{"q1"}},
		{Field: "n_total", Values: []*mcv1.Value{total}, EvidenceKeys: []string{"t1"}},
		terms("group", group),
	}}
}

// countsSpec is two studies, each a pair of arm rows in run:1 at schema v2,
// whose outcome sits on their parent.
func countsSpec() *mcv1.AnalysisSpec {
	return &mcv1.AnalysisSpec{
		TopicId: "topic:t",
		Selection: &mcv1.AnalysisSelection{
			RunId: "run:1", SchemaVersion: "v2", Measure: mcv1.AnalysisMeasure_RiskRatio,
			Outcome: keepIn("outcome", "death"), Exposure: keepIn("group", "treated"), Comparator: keepIn("group", "control"),
			Counts: &mcv1.AnalysisCounts{Events: "n_events", Total: "n_total"},
		},
		Comparability: &mcv1.AnalysisComparability{Studies: []*mcv1.AnalysisComparability_Study{
			{PaperId: "paper-a", ExposedRowId: "a-exp", ComparatorRowId: "a-cmp"},
			{PaperId: "paper-b", ExposedRowId: "b-exp", ComparatorRowId: "b-cmp"},
		}},
	}
}

// countsRun is the run, framed at schema v2 with the fields the results hold,
// every count stated.
func countsRun() *mcv1.Run {
	field := func(name, mode string) *mcv1.RunFrame_Field { return &mcv1.RunFrame_Field{Name: name, Mode: mode} }
	return &mcv1.Run{Id: "run:1", TopicId: "topic:t", Frames: []*mcv1.RunFrame{
		{Version: "v1"},
		{Version: "v2", Entities: []*mcv1.RunFrame_Entity{
			{Name: "study", Fields: []*mcv1.RunFrame_Field{field("outcome", "free")}},
			{Name: "arm", Parent: "study", Fields: []*mcv1.RunFrame_Field{field("n_events", "stated"), field("n_total", "stated"), field("group", "free")}},
		}},
	}}
}

// armField is the frame's field of the arm entity.
func armField(run *mcv1.Run, name string) *mcv1.RunFrame_Field {
	for _, f := range run.Frames[1].Entities[1].Fields {
		if f.Name == name {
			return f
		}
	}
	return nil
}

// countsResults is the run's results, by paper; paper-z is no study's.
func countsResults() map[string][]*mcv1.Result {
	return map[string][]*mcv1.Result{
		"paper-a": {{Id: "result:a", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			studyRow("a-study", "death"),
			armRow("a-exp", "a-study", "treated", number("3"), quantity(" 1,000", "1000")),
			armRow("a-cmp", "a-study", "control", number("7"), quantity("98", "98")),
		}}},
		"paper-b": {{Id: "result:b", PaperId: "paper-b", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			studyRow("b-study", "death"),
			armRow("b-exp", "b-study", "treated", number("0"), number("40")),
			armRow("b-cmp", "b-study", "control", quantity("2", "2"), number("41")),
		}}},
		"paper-z": {{Id: "result:z", PaperId: "paper-z", SchemaVersion: "v2"}},
	}
}

func TestResultRows_Rows(t *testing.T) {
	want := []Row{
		{RowID: "a-exp", PaperID: "paper-a", TreatmentEvents: 3, TreatmentTotal: 1000, ControlEvents: 7, ControlTotal: 98},
		{RowID: "b-exp", PaperID: "paper-b", TreatmentEvents: 0, TreatmentTotal: 40, ControlEvents: 2, ControlTotal: 41},
	}
	aStudy := func(r map[string][]*mcv1.Result) *mcv1.ResultRow { return r["paper-a"][0].Rows[0] }
	aExp := func(r map[string][]*mcv1.Result) *mcv1.ResultRow { return r["paper-a"][0].Rows[1] }
	aCmp := func(r map[string][]*mcv1.Result) *mcv1.ResultRow { return r["paper-a"][0].Rows[2] }
	design := func(id string) func(map[string][]*mcv1.Result) {
		return func(r map[string][]*mcv1.Result) {
			for _, paper := range []string{"paper-a", "paper-b"} {
				study := r[paper][0].Rows[0]
				study.Cells = append(study.Cells, terms("design", id))
			}
		}
	}
	tests := []struct {
		name    string
		spec    func(*mcv1.AnalysisSpec)
		results func(map[string][]*mcv1.Result)
		run     func(*mcv1.Run)
		// status, when set, is every call's answer.
		status int
		want   []Row
		kind   string // a non-retryable error's type
		error  string
		// hidden is a value the error must not carry.
		hidden string
	}{
		{
			name:  "error - a selection without counts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Counts = nil },
			kind:  "RowsNotCounts",
			error: "an analysis pools from counts, and the selection sets none. Choose the fields that hold the events and the total",
		},
		{
			name:  "error - a selection whose counts name no total",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Counts.Total = "" },
			kind:  "RowsNotCounts",
			error: "an analysis pools from counts, and the selection sets none",
		},
		{
			name: "error - variants, which the worker does not read",
			spec: func(s *mcv1.AnalysisSpec) {
				s.Comparability.Variants = []*mcv1.AnalysisComparability_Variant{{Name: "GENE*2", Raw: []string{"*2"}}}
			},
			kind:  "SpecRefused",
			error: "the spec groups variant spellings, which the stats worker does not support yet. Remove the variants to run the analysis",
		},
		{
			name:  "error - one field as both counts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Counts.Events = "n_total" },
			kind:  "SpecRefused",
			error: "the events and the total are both read from n_total, so every arm would be all events. Choose a different field for one",
		},
		{
			name: "error - a step of another measure than the selection's",
			spec: func(s *mcv1.AnalysisSpec) {
				s.Selection.Measure, s.Plan = mcv1.AnalysisMeasure_OddsRatio, effectSizes("risk_ratio")
			},
			kind:  "SpecRefused",
			error: "step s1 of the plan computes the risk ratio, but the measure is set to odds ratio. Change one to match the other",
		},
		{
			name: "success - a plan of the selection's measure",
			spec: func(s *mcv1.AnalysisSpec) { s.Plan = effectSizes("risk_ratio") },
			want: want,
		},
		{
			name:  "error - a plan marking rows as mixing adjusted ratios under counts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan = marked("mixed_adjustment") },
			kind:  "SpecRefused",
			error: "step s2 of the plan sets rows aside as mixing adjusted and unadjusted ratios, but every ratio here is computed from the selection's counts, so none is adjusted. Remove the step, or give the reason that holds",
		},
		{
			name: "success - a plan marking rows declined under counts",
			spec: func(s *mcv1.AnalysisSpec) { s.Plan = marked("declined") },
			want: want,
		},
		{name: "success - each study's arm rows' counts, as numbers and quantities", want: want},
		{
			name: "success - a result at another schema version is not read",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a1", PaperId: "paper-a", SchemaVersion: "v1", Rows: []*mcv1.ResultRow{
					armRow("a-exp", "a-study", "treated", number("5"), number("5")),
				}})
			},
			want: want,
		},
		{
			name: "success - a stated count with a passage, where the selection keeps derived values",
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.IncludeDerived = true },
			want: want,
		},
		{
			name: "success - a computed count, where the selection keeps derived values",
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.IncludeDerived = true },
			run:  func(r *mcv1.Run) { armField(r, "n_total").Mode = "computed" },
			want: want,
		},
		{
			name: "success - a stated count with no passage that a rule confirmed, where the selection keeps reported values",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[1].EvidenceKeys = nil
				aExp(r).Cells[1].Derivations = []*mcv1.ResultCell_Derivation{{Rule: "confirm", Version: "1"}}
			},
			want: want,
		},
		{
			name: "success - a derived field the row's entity does not declare is not derived",
			run:  func(r *mcv1.Run) { r.Frames[1].Entities[1].Name = "other" },
			want: want,
		},
		{
			name:    "success - an excluded paper's study gives no row, its faulty value unread",
			spec:    exclude("paper-a"),
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			want:    want[1:],
		},
		{
			name:    "success - an overlap's dropped paper's study gives no row, its faulty value unread",
			spec:    overlap("paper-b", "paper-a"),
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			want:    want[1:],
		},
		{
			name:    "success - an excluded paper's study is held to no clause",
			spec:    exclude("paper-a"),
			results: func(r map[string][]*mcv1.Result) { aStudy(r).Cells[0] = terms("outcome", "rash") },
			want:    want[1:],
		},
		{
			name:    "success - a value In keeps",
			spec:    filtered(keepIn("design", "trial", "cohort")),
			results: design("trial"),
			want:    want,
		},
		{
			name:    "success - a value NotIn keeps",
			spec:    filtered(keepNotIn("design", "case-control")),
			results: design("trial"),
			want:    want,
		},
		{
			name:    "success - a list holding one of In's values",
			results: func(r map[string][]*mcv1.Result) { aStudy(r).Cells[0] = terms("outcome", "rash", "death") },
			want:    want,
		},
		{
			name: "success - a NotIn filter keeps a row with no value for its field",
			spec: filtered(keepNotIn("setting", "clinic")),
			want: want,
		},
		{
			name: "success - the outcome on a grandparent, both arms under one group row",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).ParentKey, aCmp(r).ParentKey = "a-g1", "a-g1"
				r["paper-a"][0].Rows = append(r["paper-a"][0].Rows, &mcv1.ResultRow{Entity: "group", Key: "a-g1", ParentKey: "a-study"})
			},
			want: want,
		},
		{
			name: "success - the nearest ancestor's outcome wins",
			results: func(r map[string][]*mcv1.Result) {
				nearer := studyRow("a-nearer", "death")
				nearer.ParentKey = "a-study"
				aExp(r).ParentKey, aCmp(r).ParentKey, aStudy(r).Cells[0] = "a-nearer", "a-nearer", terms("outcome", "rash")
				r["paper-a"][0].Rows = append(r["paper-a"][0].Rows, nearer)
			},
			want: want,
		},
		{
			name:    "success - an excluded paper's missing value is not refused",
			spec:    exclude("paper-a"),
			results: func(r map[string][]*mcv1.Result) { aStudy(r).Cells = nil },
			want:    want[1:],
		},
		{
			name:    "error - no cell for the outcome on a row or its parent",
			results: func(r map[string][]*mcv1.Result) { aStudy(r).Cells = nil },
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the outcome on \"outcome\" does not keep it. Choose another row for the study, or change the selection",
		},
		{
			name: "error - a Missing value for the outcome",
			results: func(r map[string][]*mcv1.Result) {
				aStudy(r).Cells[0].Values = []*mcv1.Value{{Kind: mcv1.Value_Missing, Missing: "not_reported"}}
			},
			kind:   "RowsNotStudies",
			error:  "row a-exp, is not kept: the outcome on \"outcome\" does not keep it",
			hidden: "not_reported",
		},
		{
			name: "error - a pending term for the outcome",
			results: func(r map[string][]*mcv1.Result) {
				aStudy(r).Cells[0].Values = []*mcv1.Value{{Kind: mcv1.Value_Term, Term: &mcv1.ValueTerm{Printed: "died"}}}
			},
			kind:   "RowsNotStudies",
			error:  "row a-exp, is not kept: the outcome on \"outcome\" does not keep it",
			hidden: "died",
		},
		{
			name:    "error - no value for the exposure on the exposed row",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells = aExp(r).Cells[:2] },
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the exposure on \"group\" does not keep it",
		},
		{
			name:  "error - an In filter on a field no row holds",
			spec:  filtered(keepIn("design", "trial")),
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the filter on \"design\" does not keep it",
		},
		{
			name: "error - a parent key two rows hold",
			results: func(r map[string][]*mcv1.Result) {
				aStudy(r).Cells = nil
				r["paper-a"][0].Rows = append(r["paper-a"][0].Rows, studyRow("a-study", "death"))
			},
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the outcome on \"outcome\" reads a parent key the results of the selection's schema version hold more than once. Choose another row for the study, or change the selection",
		},
		{
			name: "success - two arms under different parents yield the study's row",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).ParentKey, aCmp(r).ParentKey = "a-g1", "a-g2"
				r["paper-a"][0].Rows = append(r["paper-a"][0].Rows,
					&mcv1.ResultRow{Entity: "group", Key: "a-g1", ParentKey: "a-study"}, &mcv1.ResultRow{Entity: "group", Key: "a-g2", ParentKey: "a-study"})
			},
			want: want,
		},
		{
			name:    "error - another outcome, on the parent",
			results: func(r map[string][]*mcv1.Result) { aStudy(r).Cells[0] = terms("outcome", "rash") },
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the outcome on \"outcome\" does not keep it. Choose another row for the study, or change the selection",
			hidden:  "rash",
		},
		{
			name: "error - another outcome, on a grandparent",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).ParentKey, aStudy(r).Cells[0] = "a-g1", terms("outcome", "rash")
				r["paper-a"][0].Rows = append(r["paper-a"][0].Rows, &mcv1.ResultRow{Entity: "group", Key: "a-g1", ParentKey: "a-study"})
			},
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the outcome on \"outcome\" does not keep it",
		},
		{
			name:    "error - another outcome, on the comparator row alone",
			results: func(r map[string][]*mcv1.Result) { aCmp(r).Cells = append(aCmp(r).Cells, terms("outcome", "rash")) },
			kind:    "RowsNotStudies",
			error:   "the comparator arm of paper-a, row a-cmp, is not kept: the outcome on \"outcome\" does not keep it",
		},
		{
			name:  "error - an exposure the exposed row contradicts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Exposure = keepIn("group", "other") },
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the exposure on \"group\" does not keep it. Choose another row for the study, or change the selection",
		},
		{
			name:  "error - a comparator the comparator row contradicts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Comparator = keepIn("group", "other") },
			kind:  "RowsNotStudies",
			error: "the comparator arm of paper-a, row a-cmp, is not kept: the comparator on \"group\" does not keep it. Choose another row for the study, or change the selection",
		},
		{
			name: "error - the arms swapped against their clauses",
			spec: func(s *mcv1.AnalysisSpec) {
				a := s.Comparability.Studies[0]
				a.ExposedRowId, a.ComparatorRowId = a.ComparatorRowId, a.ExposedRowId
			},
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-cmp, is not kept: the exposure on \"group\" does not keep it",
		},
		{
			name:    "error - a value In leaves out",
			spec:    filtered(keepIn("design", "trial")),
			results: design("case-control"),
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the filter on \"design\" does not keep it. Choose another row for the study, or change the selection",
		},
		{
			name:    "error - a value NotIn leaves out",
			spec:    filtered(keepNotIn("design", "case-control")),
			results: design("case-control"),
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the filter on \"design\" does not keep it",
		},
		{
			name:    "error - a filter with no operator leaves out as NotIn does",
			spec:    filtered(&mcv1.AnalysisFilter{Field: "design", Values: []string{"trial"}}),
			results: design("trial"),
			kind:    "RowsNotStudies",
			error:   "the exposed arm of paper-a, row a-exp, is not kept: the filter on \"design\" does not keep it",
		},
		{
			name:    "error - an arm row not in the results",
			results: func(r map[string][]*mcv1.Result) { r["paper-b"][0].Rows = r["paper-b"][0].Rows[:2] },
			kind:    "RowsNotStudies",
			error:   "the comparator arm of paper-b, row b-cmp, is not kept: the results of the selection's schema version do not hold its key once. Choose another row for the study, or change the selection",
		},
		{
			name: "error - two rows for one key",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a2", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
					armRow("a-exp", "a-study", "treated", number("3"), number("100")),
				}})
			},
			kind:  "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the results of the selection's schema version do not hold its key once. Choose another row for the study, or change the selection",
		},
		{
			name:    "error - a missing cell",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells = slices.Delete(aExp(r).Cells, 1, 2) },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_total is not one non-negative integer. Choose another field or row, or leave the study out",
		},
		{
			name:  "error - a computed count, where the selection keeps reported values",
			run:   func(r *mcv1.Run) { armField(r, "n_total").Mode = "computed" },
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_total is derived, and the selection keeps reported values only. Include derived values, or leave the study out",
		},
		{
			name:  "error - a read count, where the selection keeps reported values",
			run:   func(r *mcv1.Run) { armField(r, "n_events").Mode = "read" },
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is derived, and the selection keeps reported values only",
		},
		{
			name: "error - a count whose field sets computed, where the selection keeps reported values",
			run: func(r *mcv1.Run) {
				armField(r, "n_total").Computed = &mcv1.RunFrame_Computed{FromField: "n_events", Via: "rule"}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_total is derived, and the selection keeps reported values only",
		},
		{
			name: "error - a schema version the run has no frame at",
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.SchemaVersion = "v9" },
			kind: "SpecRefused", error: "the run has no frame at schema version v9",
		},
		{
			name: "success - a read count, where the selection keeps derived values",
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.IncludeDerived = true },
			run:  func(r *mcv1.Run) { armField(r, "n_events").Mode = "read" },
			want: want,
		},
		{
			name: "success - a count whose field sets computed, where the selection keeps derived values",
			spec: func(s *mcv1.AnalysisSpec) { s.Selection.IncludeDerived = true },
			run: func(r *mcv1.Run) {
				armField(r, "n_total").Computed = &mcv1.RunFrame_Computed{FromField: "n_events", Via: "rule"}
			},
			want: want,
		},
		{
			name:    "success - a free count with no passage, where the selection keeps reported values",
			run:     func(r *mcv1.Run) { armField(r, "n_events").Mode = "free" },
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].EvidenceKeys = nil },
			want:    want,
		},
		{
			name:    "error - a decimal count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
			hidden:  "2.5",
		},
		{
			name:    "error - a negative count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("-4") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
			hidden:  "-4",
		},
		{
			name: "error - a printed range",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[1].Values[0] = &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{
					AsPrinted: "90-110", Scale: "count", Lower: &mcv1.ValueBound{Value: "90"}, Upper: &mcv1.ValueBound{Value: "110"},
				}}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_total is not one non-negative integer. Choose another field or row, or leave the study out",
		},
		{
			name:    "error - a bound printed as a count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = quantity("<5", "5") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
			hidden:  "<5",
		},
		{
			name: "error - a percent",
			results: func(r map[string][]*mcv1.Result) {
				v := quantity("5%", "5")
				v.Quantity.Scale = "percent"
				aExp(r).Cells[0].Values[0] = v
			},
			kind:   "RowsNotStudies",
			error:  "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
			hidden: "5%",
		},
		{
			name: "error - a quantity without a scale",
			results: func(r map[string][]*mcv1.Result) {
				v := quantity("3", "3")
				v.Quantity.Scale = ""
				aExp(r).Cells[0].Values[0] = v
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
		},
		{
			name: "error - two values in a cell",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values = append(aExp(r).Cells[0].Values, number("4"))
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
		},
		{
			name: "error - a count as text",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values[0] = &mcv1.Value{Kind: mcv1.Value_Text, Text: "3"}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer. Choose another field or row, or leave the study out",
		},
		{
			name:    "error - more events than the total",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2000") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: n_total is not positive and at least n_events. Choose other fields, or leave the study out",
			hidden:  "2000",
		},
		{
			name: "error - a total of none",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values[0], aExp(r).Cells[1].Values[0] = number("0"), number("0")
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: n_total is not positive and at least n_events. Choose other fields, or leave the study out",
		},
		{
			name: "error - every study at fault is named in one message",
			results: func(r map[string][]*mcv1.Result) {
				aStudy(r).Cells = nil
				r["paper-b"][0].Rows = r["paper-b"][0].Rows[:2]
			},
			kind: "RowsNotStudies",
			error: "the exposed arm of paper-a, row a-exp, is not kept: the outcome on \"outcome\" does not keep it. Choose another row for the study, or change the selection\n" +
				"the comparator arm of paper-b, row b-cmp, is not kept: the results of the selection's schema version do not hold its key once. Choose another row for the study, or change the selection",
		},
		{
			name:   "error - a refusal does not retry, typed by its code",
			status: http.StatusForbidden,
			kind:   "not_admitted",
			error:  "403 not_admitted",
		},
		{
			name:   "error - a server error retries",
			status: http.StatusBadGateway,
			error:  "502",
		},
	}
	const (
		runPath = "/metacensus/api/v1/topic/topic:t/run/run:1"
		results = runPath + "/result"
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := countsSpec()
			if tt.spec != nil {
				tt.spec(spec)
			}
			served := countsResults()
			if tt.results != nil {
				tt.results(served)
			}
			run := countsRun()
			if tt.run != nil {
				tt.run(run)
			}
			var lists int
			var gets []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(`{"error": "no", "code": "not_admitted"}`))
					return
				}
				var answer proto.Message
				if r.Method == http.MethodGet && r.URL.Path == runPath {
					answer = run
				} else if r.Method == http.MethodGet && r.URL.Path == results && r.URL.RawQuery == "" {
					lists++
					list := &mcv1.ResultList{}
					for _, paper := range served {
						for _, res := range paper {
							list.Items = append(list.Items, &mcv1.ResultSummary{Id: res.GetId(), PaperId: res.GetPaperId(), SchemaVersion: res.GetSchemaVersion(), Rows: uint32(len(res.GetRows()))})
						}
					}
					answer = list
				} else if id, ok := strings.CutPrefix(r.URL.Path, results+"/"); ok && r.Method == http.MethodGet {
					gets = append(gets, id)
					for _, paper := range served {
						for _, res := range paper {
							if res.GetId() == id {
								answer = res
							}
						}
					}
				}
				if answer == nil {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				data, err := protojson.Marshal(answer)
				if err != nil {
					t.Errorf("marshal %s: %v", r.URL, err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write(data)
			}))
			defer s.Close()
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
			act := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			act.RegisterActivityWithOptions(ResultRows{API: &api.Client{BaseURL: s.URL, TokenFile: token, HTTP: s.Client()}}.Rows, activity.RegisterOptions{Name: "rows"})

			val, err := act.ExecuteActivity("rows", spec)

			if tt.error == "" {
				require.NoError(t, err)
				var got []Row
				require.NoError(t, val.Get(&got))
				require.Equal(t, tt.want, got)
				require.Equal(t, 1, lists)
				var fetched []string
				for _, row := range tt.want {
					fetched = append(fetched, strings.Replace(row.PaperID, "paper-", "result:", 1))
				}
				require.ElementsMatch(t, fetched, gets)
				return
			}
			require.ErrorContains(t, err, tt.error)
			if tt.hidden != "" {
				require.NotContains(t, err.Error(), tt.hidden)
			}
			var app *temporal.ApplicationError
			if tt.kind == "" {
				require.False(t, errors.As(err, &app) && app.NonRetryable(), "retryable: %v", err)
				return
			}
			require.ErrorAs(t, err, &app)
			require.True(t, app.NonRetryable())
			require.Equal(t, tt.kind, app.Type())
			if tt.kind == "SpecRefused" {
				require.Zero(t, lists, "refused before any row is read")
			}
		})
	}
}

func TestReadingRows_HeartbeatOutlastsACall(t *testing.T) {
	t.Setenv("METACENSUS_API_URL", "http://api")
	t.Setenv("METACENSUS_API_TOKEN_FILE", "token")
	client, err := ClientFromEnv()
	require.NoError(t, err)
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()

	var heartbeat time.Duration
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		heartbeat = workflow.GetActivityOptions(readingRows(ctx)).HeartbeatTimeout
		return nil
	})

	require.NoError(t, env.GetWorkflowError())
	require.Greater(t, heartbeat, client.HTTP.Timeout)
}
