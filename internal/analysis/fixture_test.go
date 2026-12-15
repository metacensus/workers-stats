package analysis

import (
	"bytes"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// fixture is stats-run's own: stats/fixtures/bcg.
var fixture = filepath.Join("..", "..", "stats", "fixtures", "bcg")

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(fixture, name))
	require.NoError(t, err)
	return data
}

// fixtureSpec is a risk-ratio spec over the fixture's rows and plan, its
// plan reading the staged rows.
func fixtureSpec(t *testing.T) *mcv1.AnalysisSpec {
	t.Helper()
	var steps []json.RawMessage
	require.NoError(t, json.Unmarshal(read(t, "plan.json"), &steps))
	spec := &mcv1.AnalysisSpec{
		TopicId: "topic:bcg", Id: "analysisspec:bcg", Revision: 2,
		Selection:     &mcv1.AnalysisSelection{Measure: mcv1.AnalysisMeasure_RiskRatio},
		Comparability: &mcv1.AnalysisComparability{},
	}
	for _, raw := range steps {
		step := &mcv1.AnalysisStep{}
		require.NoError(t, protojson.Unmarshal(raw, step))
		for _, p := range step.GetParams() {
			if p.GetName() == "input" {
				p.Value = rowsInput
			}
		}
		spec.Plan = append(spec.Plan, step)
	}
	for _, r := range fixtureRows(t) {
		spec.Comparability.Studies = append(spec.Comparability.Studies, &mcv1.AnalysisComparability_Study{PaperId: r.PaperID, RowId: r.RowID})
	}
	return spec
}

// underCounts pools spec from counts: each study's row becomes its exposed
// arm row, beside a comparator arm row of its own.
func underCounts(spec *mcv1.AnalysisSpec) {
	spec.Selection.Counts = &mcv1.AnalysisCounts{Events: "n_events", Total: "n_total"}
	for _, s := range spec.GetComparability().GetStudies() {
		s.ExposedRowId, s.ComparatorRowId, s.RowId = s.GetRowId(), s.GetRowId()+"-c", ""
	}
}

func fixtureRows(t *testing.T) []Row {
	t.Helper()
	records, err := csv.NewReader(bytes.NewReader(read(t, "inputs/bcg.csv"))).ReadAll()
	require.NoError(t, err)
	n := func(s string) uint64 {
		v, err := strconv.ParseUint(s, 10, 64)
		require.NoError(t, err)
		return v
	}
	var rows []Row
	for _, r := range records[1:] {
		rows = append(rows, Row{RowID: r[0], PaperID: r[1], TreatmentEvents: n(r[2]), TreatmentTotal: n(r[3]), ControlEvents: n(r[4]), ControlTotal: n(r[5])})
	}
	return rows
}

func fixtureResults(t *testing.T) *Results {
	t.Helper()
	r, err := ParseResults(read(t, "results.json"))
	require.NoError(t, err)
	return r
}
