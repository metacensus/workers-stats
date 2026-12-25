package analysis

import (
	"cmp"
	"errors"
	"fmt"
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
	if err := measures(spec.GetPlan(), spec.GetSelection().GetMeasure()); err != nil {
		return err
	}
	return adjusted(spec.GetPlan(), spec.GetSelection())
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

// adjusted refuses a plan with a step that sets rows aside as mixing
// adjusted and unadjusted ratios under a selection of counts, from which
// every ratio is computed unadjusted.
func adjusted(plan []*mcv1.AnalysisStep, sel *mcv1.AnalysisSelection) error {
	if sel.GetCounts() == nil {
		return nil
	}
	for _, s := range plan {
		if s.GetCall() == "not_poolable" && param(s, "reason") == "mixed_adjustment" {
			return fmt.Errorf("step %s of the plan sets rows aside as mixing adjusted and unadjusted ratios, but every ratio here is computed from the selection's counts, so none is adjusted. Remove the step, or give the reason that holds", s.GetStep())
		}
	}
	return nil
}
