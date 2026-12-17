package analysis

import (
	"strconv"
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
		about    *mcv1.AnalysisMessage_About
		want     []string
		wantNone []string
	}{
		{
			name:     "success - a pooled estimate by step holds its finding and its values alone",
			about:    &mcv1.AnalysisMessage_About{AnalysisId: "analysis:1", Step: "pool"},
			want:     []string{`"pool/estimate"`, `"1.25"`, `"0.75"`, `"stats-0.1.0"`},
			wantNone: []string{"9.99", "2.50", "paper:x"},
		},
		{
			name:     "success - a ref inside a not-poolable study holds that finding by its refs",
			about:    &mcv1.AnalysisMessage_About{AnalysisId: "analysis:1", Step: "split", Ref: "split/estimate/paper:x"},
			want:     []string{`"paper:x"`, `"2.50"`},
			wantNone: []string{"1.25"},
		},
		{
			name:     "success - a step no finding holds says so",
			about:    &mcv1.AnalysisMessage_About{AnalysisId: "analysis:1", Step: "nothing"},
			want:     []string{"analysis:1 has no finding for step"},
			wantNone: []string{"1.25"},
		},
		{
			name:  "success - the Analysis id alone names no finding",
			about: &mcv1.AnalysisMessage_About{AnalysisId: "analysis:1"},
			want:  []string{"analysis:1 has no finding for step"},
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
		name string
		// others and under are the receipt's values outside and under the step.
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
			got, err := explainBlock(analysis, &mcv1.AnalysisMessage_About{AnalysisId: "analysis:1", Step: "pool"})
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.LessOrEqual(t, len(got), artifactMax)
		})
	}
}
