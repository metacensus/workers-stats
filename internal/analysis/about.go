package analysis

import (
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// explainBlock is the text appended to a member's message about a finding: that finding and the receipt values under its step, as contract JSON.
func explainBlock(analysis *mcv1.Analysis, about *mcv1.AnalysisChatMessage_About) (string, error) {
	step := about.GetStep()
	if step == "" {
		step, _, _ = strings.Cut(about.GetRef(), "/")
	}
	prefix := step + "/"
	if step == "" {
		return "\n\n[The message names no step]", nil
	}
	var found []*mcv1.AnalysisFinding
	for _, f := range analysis.GetFindings() {
		if findingStep(f) == step || anyRef(f, prefix) {
			found = append(found, f)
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

// cellBlock is the text appended to a member's message about a run cell:
// that cell and the row it comes from, as contract JSON.
func cellBlock(result *mcv1.Result, cell *mcv1.AnalysisCell) (string, error) {
	i := slices.IndexFunc(result.GetRows(), func(r *mcv1.ResultRow) bool { return r.GetKey() == cell.GetRowId() })
	if i < 0 {
		return fmt.Sprintf("\n\n[The run holds no row %s]", cell.GetRowId()), nil
	}
	found := trimmed(result, result.GetRows()[i], cell.GetField())
	if len(found.GetRows()[0].GetCells()) == 0 {
		return fmt.Sprintf("\n\n[Row %s holds no field %s]", cell.GetRowId(), cell.GetField()), nil
	}
	data, err := protojson.MarshalOptions{Multiline: true}.Marshal(found)
	if err != nil {
		return "", err
	}
	if len(data) > artifactMax {
		return "", fmt.Errorf("the block for the cell %s of row %s is %d bytes, past %d", cell.GetField(), cell.GetRowId(), len(data), artifactMax)
	}
	return fmt.Sprintf("\n\n[The cell %s of row %s and the row it comes from]\n%s", cell.GetField(), cell.GetRowId(), data), nil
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

func anyRef(f *mcv1.AnalysisFinding, prefix string) bool {
	refs := []string{
		f.GetPooledEstimate().GetEstimate(), f.GetPooledEstimate().GetCi95Lower(), f.GetPooledEstimate().GetCi95Upper(),
		f.GetHeterogeneity().GetISquared(), f.GetHeterogeneity().GetTauSquared(), f.GetHeterogeneity().GetPValue(),
	}
	studies := slices.Concat(f.GetPooledEstimate().GetRows(), f.GetNotPoolable().GetStudies())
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
