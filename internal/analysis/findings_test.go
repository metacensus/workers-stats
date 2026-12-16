package analysis

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// findings is an output over the fixture's results that Check passes.
func findings() *mcv1.AnalysisUpdateRequest {
	return &mcv1.AnalysisUpdateRequest{Findings: []*mcv1.AnalysisFinding{
		{Kind: mcv1.AnalysisFinding_PooledEstimate, PooledEstimate: &mcv1.AnalysisPooledEstimate{
			Step: "s4", Measure: mcv1.AnalysisMeasure_RiskRatio,
			Estimate: "s4/estimate", Ci95Lower: "s4/ci95_lower", Ci95Upper: "s4/ci95_upper",
			Rows: []*mcv1.AnalysisStudyEstimate{{
				PaperId: "aronson-1948", RowId: "bcg-01",
				Estimate: "s1/estimate/aronson-1948", Ci95Lower: "s1/ci95_lower/aronson-1948", Ci95Upper: "s1/ci95_upper/aronson-1948", Weight: "s4/weight/aronson-1948",
			}},
		}},
		{Kind: mcv1.AnalysisFinding_Heterogeneity, Heterogeneity: &mcv1.AnalysisHeterogeneity{
			Step: "s5", ISquared: "s5/i_squared", TauSquared: "s5/tau_squared", PValue: "s5/p_value",
		}},
		{Kind: mcv1.AnalysisFinding_Table, Table: &mcv1.AnalysisTable{
			Step: "s2", Title: "Fixed effect",
			Columns: []*mcv1.AnalysisTable_Column{{Key: "m", Role: mcv1.AnalysisTable_Column_Label}, {Key: "e", Role: mcv1.AnalysisTable_Column_Estimate}},
			Rows:    []*mcv1.AnalysisTable_Row{{Cells: []*mcv1.AnalysisTable_Cell{{Text: "Pooled"}, {Value: "s2/estimate"}}}},
		}},
		{Kind: mcv1.AnalysisFinding_Narrative, Narrative: &mcv1.AnalysisNarrative{Text: "Vaccination lowers the risk: {s4/estimate}."}},
		{Kind: mcv1.AnalysisFinding_NotPoolable, NotPoolable: &mcv1.AnalysisNotPoolable{
			Reasons: []mcv1.AnalysisNotPoolable_Reason{mcv1.AnalysisNotPoolable_Declined},
			Studies: []*mcv1.AnalysisStudyEstimate{{PaperId: "tpt-madras-1980", RowId: "bcg-08", Estimate: "s7/estimate/tpt-madras-1980"}},
			Unblock: "Fixture: shows a row marked not poolable.",
		}},
	}}
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name   string
		change func(*mcv1.AnalysisUpdateRequest)
		error  string
	}{
		{name: "success - every reference resolves"},
		{
			name:   "error - a receipt set by the agent",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Receipt = &mcv1.AnalysisReceipt{} },
			error:  "set only findings",
		},
		{
			name:   "error - no findings",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings = nil },
			error:  "no findings",
		},
		{
			name:   "error - a number written rather than referenced",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[0].PooledEstimate.Estimate = "0.49" },
			error:  `findings[0]: "0.49" is not a value`,
		},
		{
			name:   "error - a narrative citing no value",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Narrative.Text = "About {s4/odds}." },
			error:  `findings[3]: "s4/odds" is not a value`,
		},
		{
			name:   "error - a step outside the plan",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[1].Heterogeneity.Step = "s99" },
			error:  `step "s99" is not in the plan`,
		},
		{
			name: "error - a measure not the selection's",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Measure = mcv1.AnalysisMeasure_OddsRatio
			},
			error: "measure OddsRatio is not the selection's RiskRatio",
		},
		{
			name:   "error - another kind's message",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Kind = mcv1.AnalysisFinding_Inclusion },
			error:  "findings[3]: kind Inclusion holds that kind's message alone",
		},
		{
			name:   "error - a value in a Label column",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[2].Table.Rows[0].Cells[0].Value = "s2/estimate" },
			error:  "a Label column holds text",
		},
		{
			name: "error - a study estimate citing another paper's value",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Rows[0].Estimate = "s1/estimate/tpt-madras-1980"
			},
			error: `"s1/estimate/tpt-madras-1980" does not end in /aronson-1948`,
		},
		{
			name: "error - a not-poolable study citing another paper's value",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[4].NotPoolable.Studies[0].Estimate = "s1/estimate/aronson-1948"
			},
			error: `studies[0]: "s1/estimate/aronson-1948" does not end in /tpt-madras-1980`,
		},
		{
			name:   "error - a row the plan did not mark",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings = o.Findings[:4] },
			error:  `are not the rows the plan marked: ["bcg-08"]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := findings()
			if tt.change != nil {
				tt.change(out)
			}
			err := Check(out, fixtureSpec(t), fixtureResults(t))
			if tt.error == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.error)
		})
	}
}

func TestReceipt(t *testing.T) {
	results := &Results{Library: "stats-0.1.0", Values: []Value{{Ref: "s2/estimate", Value: "0.5"}}}
	now := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	got := Receipt([]byte("a"), results, 3, now)
	want := &mcv1.AnalysisReceipt{
		Manifest: "sha256:ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb",
		Library:  "stats-0.1.0",
		Values:   []*mcv1.AnalysisReceipt_Value{{Ref: "s2/estimate", Value: "0.5"}},
	}
	require.Len(t, got.GetFits(), 1)
	require.Equal(t, uint32(3), got.GetFits()[0].GetSpecRevision())
	require.Equal(t, now, got.GetFits()[0].GetTime().AsTime())
	got.Fits = nil
	require.True(t, proto.Equal(want, got), "%v", got)
}

func TestParseResults(t *testing.T) {
	_, err := ParseResults([]byte(`{"library": "stats-0.1.0", "extra": 1}`))
	require.ErrorContains(t, err, `unknown field "extra"`)
}
