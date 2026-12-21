package analysis

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// agrees refuses a spec whose own parts cannot give the result it names.
func agrees(spec *mcv1.AnalysisSpec) error {
	if len(spec.GetComparability().GetVariants()) > 0 {
		return errors.New("the spec groups variant spellings, which the stats worker does not support yet. Remove the variants to run the analysis")
	}
	if c := spec.GetSelection().GetCounts(); c.GetEvents() == c.GetTotal() {
		return fmt.Errorf("the events and the total are both read from %s, so every arm would be all events. Choose a different field for one", c.GetTotal())
	}
	return measures(spec.GetPlan(), spec.GetSelection().GetMeasure())
}

// measureParams is each measure as an effect_sizes step spells it.
var measureParams = map[mcv1.AnalysisMeasure_Kind]string{
	mcv1.AnalysisMeasure_OddsRatio: "odds_ratio",
	mcv1.AnalysisMeasure_RiskRatio: "risk_ratio",
}

// measures refuses a plan with a step that computes another measure than the
// selection's, whose name its number would be shown under.
func measures(plan []*mcv1.AnalysisStep, measure mcv1.AnalysisMeasure_Kind) error {
	want := cmp.Or(measureParams[measure], measure.String())
	for _, s := range plan {
		for _, p := range s.GetParams() {
			if s.GetCall() == "effect_sizes" && p.GetName() == "measure" && p.GetValue() != want {
				return fmt.Errorf("step %s of the plan computes the %s, but the measure is set to %s. Change one to match the other", s.GetStep(), strings.ReplaceAll(p.GetValue(), "_", " "), strings.ReplaceAll(want, "_", " "))
			}
		}
	}
	return nil
}

// clause is one of a selection's clauses or filters, by its name.
type clause struct {
	name string
	*mcv1.AnalysisFilter
}

// fits refuses a side's arm row the outcome, a filter or the side's own clause
// does not keep: a row with no value fails In and passes NotIn.
func fits(sel *mcv1.AnalysisSelection, byKey map[string][]*mcv1.ResultRow, row *mcv1.ResultRow, side, paper string) error {
	own := clause{"exposure", sel.GetExposure()}
	if side == "comparator" {
		own = clause{"comparator", sel.GetComparator()}
	}
	clauses := []clause{{"outcome", sel.GetOutcome()}, own}
	for _, filter := range sel.GetFilters() {
		clauses = append(clauses, clause{"filter", filter})
	}
	for _, c := range clauses {
		held, err := entries(byKey, row, c.GetField(), paper)
		if err != nil {
			return err
		}
		if len(held) == 0 && c.GetOperator() == mcv1.AnalysisFilter_In {
			return notStudies("the %s arm of %s, row %s, has no value for %s, which the %s keeps only by a value. Choose another row for the study, or change the %[5]s", side, paper, row.GetKey(), c.GetField(), c.name)
		}
		holds := slices.ContainsFunc(held, func(id string) bool { return slices.Contains(c.GetValues(), id) })
		if holds != (c.GetOperator() == mcv1.AnalysisFilter_In) {
			return notStudies("the %s arm of %s, row %s, has a value for %s that the %s does not keep. Choose another row for the study, or change the %[5]s", side, paper, row.GetKey(), c.GetField(), c.name)
		}
	}
	return nil
}

// entries is the vocabulary entries, which a filter's values are, that a row
// names for a field, or else its nearest ancestor that names one. A Missing
// value, a pending term and a value of no vocabulary name none. A parent key
// the paper's rows hold other than once is refused.
func entries(byKey map[string][]*mcv1.ResultRow, row *mcv1.ResultRow, field, paper string) ([]string, error) {
	// No chain of ancestors is longer than the paper's rows.
	for range byKey {
		var ids []string
		for _, c := range row.GetCells() {
			for _, v := range c.GetValues() {
				if id := v.GetTerm().GetId(); c.GetField() == field && id != "" {
					ids = append(ids, id)
				}
			}
		}
		parent := byKey[row.GetParentKey()]
		if len(ids) > 0 || row.GetParentKey() == "" || len(parent) == 0 {
			return ids, nil
		}
		if len(parent) > 1 {
			return nil, notStudies("row %s of %s has parent %s, which the run's results hold %d times, not once. Choose another row for the study", row.GetKey(), paper, row.GetParentKey(), len(parent))
		}
		row = parent[0]
	}
	return nil, nil
}
