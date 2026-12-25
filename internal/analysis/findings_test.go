package analysis

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// fixturePapers are the fixture's papers in row order, and the row each stands
// for.
var fixturePapers = []struct{ paper, row string }{
	{"aronson-1948", "bcg-01"}, {"ferguson-simes-1949", "bcg-02"}, {"rosenthal-1960", "bcg-03"},
	{"hart-sutherland-1977", "bcg-04"}, {"frimodt-moller-1973", "bcg-05"}, {"stein-aronson-1953", "bcg-06"},
	{"vandiviere-1973", "bcg-07"}, {"tpt-madras-1980", "bcg-08"}, {"coetzee-berjak-1968", "bcg-09"},
	{"rosenthal-1961", "bcg-10"}, {"comstock-1974", "bcg-11"}, {"comstock-webster-1969", "bcg-12"},
	{"comstock-1976", "bcg-13"},
}

// pooled is a finding of pool step, over effect_sizes step source, with a
// row for each paper it weighed: every paper but those in left.
func pooled(step, source string, measure mcv1.AnalysisMeasure_Kind, left ...string) *mcv1.AnalysisFinding {
	p := &mcv1.AnalysisPooledEstimate{
		Step: step, Measure: measure,
		Estimate: step + "/estimate", Ci95Lower: step + "/ci95_lower", Ci95Upper: step + "/ci95_upper",
	}
	for _, r := range fixturePapers {
		if !slices.Contains(left, r.paper) {
			p.Rows = append(p.Rows, &mcv1.AnalysisStudyEstimate{
				PaperId: r.paper, RowId: r.row,
				Estimate: source + "/estimate/" + r.paper, Ci95Lower: source + "/ci95_lower/" + r.paper, Ci95Upper: source + "/ci95_upper/" + r.paper,
				Weight: step + "/weight/" + r.paper,
			})
		}
	}
	return &mcv1.AnalysisFinding{Kind: mcv1.AnalysisFinding_PooledEstimate, PooledEstimate: p}
}

func heterogeneity(step string) *mcv1.AnalysisFinding {
	return &mcv1.AnalysisFinding{Kind: mcv1.AnalysisFinding_Heterogeneity, Heterogeneity: &mcv1.AnalysisHeterogeneity{
		Step: step, ISquared: step + "/i_squared", TauSquared: step + "/tau_squared", PValue: step + "/p_value",
	}}
}

// findings is an output over the fixture's results that Check passes: each
// pool and heterogeneity step reported from its own values. A paper in left
// is one the results do not hold.
func findings(left ...string) *mcv1.AnalysisUpdateRequest {
	return &mcv1.AnalysisUpdateRequest{Findings: []*mcv1.AnalysisFinding{
		pooled("s4", "s1", mcv1.AnalysisMeasure_RiskRatio, left...),
		heterogeneity("s5"),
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
		pooled("s2", "s1", mcv1.AnalysisMeasure_RiskRatio, left...),
		pooled("s3", "s1", mcv1.AnalysisMeasure_RiskRatio, left...),
		pooled("s9", "s7", mcv1.AnalysisMeasure_RiskRatio, slices.Concat(left, []string{"tpt-madras-1980"})...),
		heterogeneity("s10"),
	}}
}

// asBefore is findings() as an agent wrote it before Check held each finding
// to its own step: one pool, one row, no s2, s3, s9 or s10.
func asBefore() *mcv1.AnalysisUpdateRequest {
	out := findings()
	out.Findings[0].PooledEstimate.Rows = out.Findings[0].PooledEstimate.Rows[:1]
	out.Findings[0].PooledEstimate.Rows[0].Estimate = "s1/estimate/aronson-1948"
	out.Findings = out.Findings[:5]
	return out
}

// randomOnly pools the fixture's fixed-effect step, s2, by random effects, so
// every pool step of its plan does.
func randomOnly(s *mcv1.AnalysisSpec) {
	i := slices.IndexFunc(s.Plan, func(st *mcv1.AnalysisStep) bool { return st.GetStep() == "s2" })
	if i < 0 {
		panic("the fixture has no step s2")
	}
	j := slices.IndexFunc(s.Plan[i].Params, func(p *mcv1.AnalysisStep_Param) bool { return p.GetName() == "method" })
	if j < 0 {
		panic("step s2 has no method param")
	}
	s.Plan[i].Params[j].Value = "random_effects"
}

// noPool leaves the fixture's plan its non-pool steps.
func noPool(s *mcv1.AnalysisSpec) {
	s.Plan = slices.DeleteFunc(s.Plan, func(st *mcv1.AnalysisStep) bool { return st.GetCall() == "pool" })
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name   string
		spec   func(*mcv1.AnalysisSpec)
		change func(*mcv1.AnalysisUpdateRequest)
		before bool // the output Check held before findingsOwnStepChange, checked without it
		loose  bool // checked without the narrative check, as before findingsNarrativeChange
		error  string
	}{
		{name: "success - every reference resolves"},
		{name: "success - an output before the own-step check, checked without it", before: true},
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
			name: "error - a narrative naming fixed effect over random-effects pools",
			spec: randomOnly,
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text = "The fixed-effect estimate: {s4/estimate}."
			},
			error: "findings[3]: the narrative names fixed effect pooling, but the plan pools by random effects: name the plan's method",
		},
		{
			name: "success - a narrative naming random effects over random-effects pools",
			spec: randomOnly,
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text = "The random_effects estimate: {s4/estimate}."
			},
		},
		{
			name: "success - a narrative contrasting random effects with fixed effect over random-effects pools",
			spec: randomOnly,
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text = "Pooled by random effects rather than a fixed-effect model: {s4/estimate}."
			},
		},
		{name: "success - a narrative naming no method", spec: randomOnly},
		{
			name:   "error - a narrative citing a pool step's interval without its estimate",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Narrative.Text += " At least {s3/ci95_lower}." },
			error:  "findings[3]: the narrative cites step s3 but not its estimate, {s3/estimate}: state the pooled ratio",
		},
		{
			name:   "error - a narrative citing a pool step's upper bound without its estimate",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[3].Narrative.Text += " At most {s3/ci95_upper}." },
			error:  "findings[3]: the narrative cites step s3 but not its estimate, {s3/estimate}: state the pooled ratio",
		},
		{
			name: "error - a narrative naming a method over a plan with no pool step",
			spec: noPool,
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text = "The fixed-effect estimate: {s4/estimate}."
			},
			error: "findings[3]: the narrative names fixed effect pooling, but the plan pools nothing: name no pooling method",
		},
		{
			name: "success - a narrative citing a pool step's weight alone",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text += " Weighed at {s3/weight/aronson-1948}."
			},
		},
		{
			name:  "success - a narrative checked without the narrative check keeps its method and citations",
			spec:  randomOnly,
			loose: true,
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[3].Narrative.Text = "The fixed-effect estimate is at least {s3/ci95_lower}."
			},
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
			name:   "error - an output before the own-step check, checked with it",
			change: func(o *mcv1.AnalysisUpdateRequest) { *o = *asBefore() },
			error:  "step s4 weighed paper",
		},
		{
			name:   "error - a pool step's estimate taken from another pool step",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[0].PooledEstimate.Estimate = "s3/estimate" },
			error:  `estimate is "s3/estimate", not "s4/estimate"`,
		},
		{
			name:   "error - a heterogeneity citing another step's statistics",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[1].Heterogeneity.ISquared = "s10/i_squared" },
			error:  `i_squared is "s10/i_squared", not "s5/i_squared"`,
		},
		{
			name: "error - a paper the pool weighed left out of its rows",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Rows = o.Findings[0].PooledEstimate.Rows[1:]
			},
			error: `step s4 weighed paper "aronson-1948": list its row`,
		},
		{
			name: "error - a paper the pool left out in its rows",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[7] = pooled("s9", "s7", mcv1.AnalysisMeasure_RiskRatio)
			},
			error: `step s9 did not weigh paper "tpt-madras-1980"`,
		},
		{
			name: "error - a row's weight from another pool step",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Rows[0].Weight = "s3/weight/aronson-1948"
			},
			error: `weight is "s3/weight/aronson-1948", not "s4/weight/aronson-1948"`,
		},
		{
			name: "error - a row's estimate from an effect_sizes step the pool does not read",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[0].PooledEstimate.Rows[0].Estimate = "s7/estimate/aronson-1948"
			},
			error: `estimate is "s7/estimate/aronson-1948", not "s1/estimate/aronson-1948"`,
		},
		{
			name:   "error - a pool step never reported",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings = slices.Delete(o.Findings, 6, 7) },
			error:  `pool step "s3" has no finding`,
		},
		{
			name:   "error - a heterogeneity step never reported",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings = o.Findings[:8] },
			error:  `heterogeneity step "s10" has no finding`,
		},
		{
			name:   "error - a pooled estimate of a step that is not a pool",
			change: func(o *mcv1.AnalysisUpdateRequest) { o.Findings[0].PooledEstimate.Step = "s1" },
			error:  `step "s1" is not a pool step`,
		},
		{
			name: "error - an Inclusion finding",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings = append(o.Findings, &mcv1.AnalysisFinding{Kind: mcv1.AnalysisFinding_Inclusion, Inclusion: &mcv1.AnalysisInclusion{}})
			},
			error: "an Inclusion finding is not yours to write",
		},
		{
			name: "error - a pool step reported twice",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings = append(o.Findings, pooled("s4", "s1", mcv1.AnalysisMeasure_RiskRatio))
			},
			error: `step "s4" is reported twice`,
		},
		{
			name: "success - a studyless not-poolable finding keeps its reason",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings = append(o.Findings, &mcv1.AnalysisFinding{Kind: mcv1.AnalysisFinding_NotPoolable, NotPoolable: &mcv1.AnalysisNotPoolable{
					Reasons: []mcv1.AnalysisNotPoolable_Reason{mcv1.AnalysisNotPoolable_Declined}, Unblock: "Fixture: a question these studies cannot answer.",
				}})
			},
		},
		{
			name: "error - a not-poolable reason other than its rows'",
			change: func(o *mcv1.AnalysisUpdateRequest) {
				o.Findings[4].NotPoolable.Reasons = []mcv1.AnalysisNotPoolable_Reason{mcv1.AnalysisNotPoolable_MixedAdjustment}
			},
			error: `reasons [MixedAdjustment] are not the plan's for its rows: [Declined]`,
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
			if tt.before {
				out = asBefore()
			}
			if tt.change != nil {
				tt.change(out)
			}
			spec := fixtureSpec(t)
			if tt.spec != nil {
				tt.spec(spec)
			}
			err := Check(out, spec, fixtureResults(t), holds{ownStep: !tt.before, narrative: !tt.loose})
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
	got := Receipt(digest(RowsFile, []byte("a")), results, 3, now)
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
