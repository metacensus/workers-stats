package analysis

import (
	"fmt"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// explainBlock is what follows a member's text when the message is about a
// finding of an Analysis: the Analysis cut to the finding of the step it
// names and the receipt's values under that step, as contract JSON. A step no finding holds gets a
// line saying so. It errs past artifactMax.
func explainBlock(analysis *mcv1.Analysis, about *mcv1.AnalysisMessage_About) (string, error) {
	step := about.GetStep()
	if step == "" {
		step, _, _ = strings.Cut(about.GetRef(), "/")
	}
	prefix := step + "/"
	var found []*mcv1.AnalysisFinding
	if step != "" {
		for _, f := range analysis.GetFindings() {
			if findingStep(f) == step || anyRef(f, prefix) {
				found = append(found, f)
			}
		}
	}
	if len(found) == 0 {
		return fmt.Sprintf("\n\n[%s has no finding for step %q]", analysis.GetId(), step), nil
	}
	receipt := &mcv1.AnalysisReceipt{Library: analysis.GetReceipt().GetLibrary()}
	for _, v := range analysis.GetReceipt().GetValues() {
		if strings.HasPrefix(v.GetRef(), prefix) {
			receipt.Values = append(receipt.Values, v)
		}
	}
	data, err := protojson.MarshalOptions{Multiline: true}.Marshal(&mcv1.Analysis{Id: analysis.GetId(), Findings: found, Receipt: receipt})
	if err != nil {
		return "", err
	}
	if len(data) > artifactMax {
		return "", fmt.Errorf("the block for step %q is %d bytes, past %d", step, len(data), artifactMax)
	}
	return fmt.Sprintf("\n\n[The finding of step %q and the receipt values under it]\n%s", step, data), nil
}

func findingStep(f *mcv1.AnalysisFinding) string {
	switch {
	case f.GetPooledEstimate() != nil:
		return f.GetPooledEstimate().GetStep()
	case f.GetHeterogeneity() != nil:
		return f.GetHeterogeneity().GetStep()
	case f.GetTable() != nil:
		return f.GetTable().GetStep()
	}
	return ""
}

// anyRef reports whether a reference the finding holds starts with prefix.
func anyRef(f *mcv1.AnalysisFinding, prefix string) bool {
	refs := []string{
		f.GetPooledEstimate().GetEstimate(), f.GetPooledEstimate().GetCi95Lower(), f.GetPooledEstimate().GetCi95Upper(),
		f.GetHeterogeneity().GetISquared(), f.GetHeterogeneity().GetTauSquared(), f.GetHeterogeneity().GetPValue(),
	}
	studies := append(f.GetPooledEstimate().GetRows(), f.GetNotPoolable().GetStudies()...)
	for _, s := range studies {
		refs = append(refs, s.GetEstimate(), s.GetCi95Lower(), s.GetCi95Upper(), s.GetWeight())
	}
	for _, r := range f.GetTable().GetRows() {
		for _, c := range r.GetCells() {
			refs = append(refs, c.GetValue())
		}
	}
	for _, r := range refs {
		if strings.HasPrefix(r, prefix) {
			return true
		}
	}
	return false
}
