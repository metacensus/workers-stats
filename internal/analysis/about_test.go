package analysis

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestExplainBlock(t *testing.T) {
	analysis := &mcv1.Analysis{
		Id: "analysis:1",
		Findings: []*mcv1.AnalysisFinding{
			{Kind: mcv1.AnalysisFinding_PooledEstimate, PooledEstimate: &mcv1.AnalysisPooledEstimate{Step: "pool", Estimate: "pool/estimate", Ci95Lower: "pool/ci95Lower", Ci95Upper: "pool/ci95Upper"}},
			{Kind: mcv1.AnalysisFinding_NotPoolable, NotPoolable: &mcv1.AnalysisNotPoolable{Studies: []*mcv1.AnalysisStudyEstimate{{PaperId: "paper:x", Estimate: "split/estimate/paper:x"}}}},
		},
		Receipt: &mcv1.AnalysisReceipt{Library: "stats-0.1.0", Values: []*mcv1.AnalysisReceipt_Value{
			{Ref: "pool/estimate", Value: "1.25"},
			{Ref: "pool/ci95Lower", Value: "0.75"},
			{Ref: "pooled/estimate", Value: "9.99"},
			{Ref: "split/estimate/paper:x", Value: "2.50"},
		}},
	}
	tests := []struct {
		name     string
		about    *mcv1.AnalysisChatMessage_About
		want     []string
		wantNone []string
	}{
		{
			name:     "success - a pooled estimate by step holds its finding and its values alone",
			about:    &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Step: "pool"},
			want:     []string{`"pool/estimate"`, `"1.25"`, `"0.75"`, `"stats-0.1.0"`},
			wantNone: []string{"9.99", "2.50", "paper:x"},
		},
		{
			name:     "success - a ref inside a not-poolable study holds that finding by its refs",
			about:    &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Step: "split", Ref: "split/estimate/paper:x"},
			want:     []string{`"paper:x"`, `"2.50"`},
			wantNone: []string{"1.25"},
		},
		{
			name:     "success - a step no finding holds says so",
			about:    &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Step: "nothing"},
			want:     []string{"analysis:1 has no finding for step"},
			wantNone: []string{"1.25"},
		},
		{
			name:  "success - the Analysis id alone names no step",
			about: &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1"},
			want:  []string{"names no step"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := explainBlock(analysis, tt.about)
			require.NoError(t, err)
			for _, w := range tt.want {
				require.Contains(t, got, w)
			}
			for _, w := range tt.wantNone {
				require.NotContains(t, got, w)
			}
		})
	}
}

func TestExplainBlock_Size(t *testing.T) {
	tests := []struct {
		name          string
		others, under int
		wantErr       bool
	}{
		{name: "success - values of other steps never count", others: 5000, under: 3},
		{name: "error - a step whose values pass the bound", under: 4000, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			analysis := &mcv1.Analysis{
				Id:       "analysis:1",
				Findings: []*mcv1.AnalysisFinding{{PooledEstimate: &mcv1.AnalysisPooledEstimate{Step: "pool", Estimate: "pool/v0"}}},
				Receipt:  &mcv1.AnalysisReceipt{},
			}
			add := func(prefix string, n int) {
				for i := range n {
					analysis.Receipt.Values = append(analysis.Receipt.Values, &mcv1.AnalysisReceipt_Value{Ref: prefix + "/v" + strconv.Itoa(i), Value: "1.00000000"})
				}
			}
			add("other", tt.others)
			add("pool", tt.under)
			got, err := explainBlock(analysis, &mcv1.AnalysisChatMessage_About{AnalysisId: "analysis:1", Step: "pool"})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.LessOrEqual(t, len(got), artifactMax)
		})
	}
}

func TestCellBlock(t *testing.T) {
	result := func(rows ...*mcv1.ResultRow) *mcv1.Result {
		return &mcv1.Result{Id: "result:a", RunId: "run:1", PaperId: "paper-a", SchemaVersion: "v2", Rows: rows}
	}
	arm := armRow("a-exp", "a-study", "treated", number("3"), number("100"))
	cell := &mcv1.AnalysisCell{RowId: "a-exp", Field: "n_events"}
	tests := []struct {
		name     string
		result   *mcv1.Result
		want     []string
		wantNone []string
		wantErr  bool
	}{
		{
			name:     "success - a found cell holds its values and its row, and no other cell",
			result:   result(studyRow("a-study", "death"), arm),
			want:     []string{"[The cell n_events of row a-exp and the row it comes from]", `"a-exp"`, `"a-study"`, `"3"`, `"paper-a"`},
			wantNone: []string{`"100"`, "treated", "death"},
		},
		{name: "success - a row the run does not hold says so", result: &mcv1.Result{}, want: []string{"[The run holds no row a-exp]"}},
		{name: "success - a row without the field says so", result: result(studyRow("a-exp", "death")), want: []string{"[Row a-exp holds no field n_events]"}, wantNone: []string{"death"}},
		{
			name: "error - a cell past the bound",
			result: result(&mcv1.ResultRow{Key: "a-exp", Cells: []*mcv1.ResultCell{
				{Field: "n_events", Values: []*mcv1.Value{{Kind: mcv1.Value_Text, Text: strings.Repeat("x", artifactMax)}}},
			}}),
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := cellBlock(tt.result, cell)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			for _, w := range tt.want {
				require.Contains(t, got, w)
			}
			for _, w := range tt.wantNone {
				require.NotContains(t, got, w)
			}
		})
	}
}
