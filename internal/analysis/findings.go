package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// Results is stats-run's results.json.
type Results struct {
	Library   string      `json:"library"`
	NotPooled []NotPooled `json:"notPooled"`
	Values    []Value     `json:"values"`
}

type NotPooled struct {
	PaperID string `json:"paperId"`
	Reason  string `json:"reason"`
	RowID   string `json:"rowId"`
	Step    string `json:"step"`
}

type Value struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

// ParseResults decodes results.json strictly.
func ParseResults(data []byte) (*Results, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	r := &Results{}
	if err := d.Decode(r); err != nil {
		return nil, fmt.Errorf("%s: %w", ResultsFile, err)
	}
	return r, nil
}

// Receipt is what the run read, ran and recorded: the staged rows' digest,
// the library, one fit of the spec's revision at now, and every value. The
// service sets each fit's after_result_seen.
func Receipt(rows []byte, results *Results, revision uint32, now time.Time) *mcv1.AnalysisReceipt {
	values := make([]*mcv1.AnalysisReceipt_Value, len(results.Values))
	for i, v := range results.Values {
		values[i] = &mcv1.AnalysisReceipt_Value{Ref: v.Ref, Value: v.Value}
	}
	return &mcv1.AnalysisReceipt{
		Manifest: fmt.Sprintf("sha256:%x", sha256.Sum256(rows)),
		Library:  results.Library,
		Fits:     []*mcv1.AnalysisReceipt_Fit{{SpecRevision: revision, Time: timestamppb.New(now)}},
		Values:   values,
	}
}

// braces is a narrative's reference: "{s2/estimate}".
var braces = regexp.MustCompile(`\{([^{}]+)\}`)

// Check answers every way the agent's output fails the run it cites, each a
// line the agent can act on; nil when it holds. The agent sets findings
// alone: After fills the rest. With own, each finding is also held to what
// its own step computed, as ownSteps says.
func Check(out *mcv1.AnalysisUpdateRequest, spec *mcv1.AnalysisSpec, results *Results, own bool) error {
	c := &checker{
		values: map[string]bool{},
		steps:  map[string]bool{},
		calls:  map[string]*mcv1.AnalysisStep{},
	}
	for _, v := range results.Values {
		c.values[v.Ref] = true
	}
	for _, s := range spec.GetPlan() {
		c.steps[s.GetStep()] = true
		c.calls[s.GetStep()] = s
	}
	if out.GetTopicId() != "" || out.GetAnalysisId() != "" || out.GetStatus() != mcv1.Analysis_Unspecified || out.GetError() != "" || out.GetReceipt() != nil {
		c.fail("set only findings; topicId, analysisId, status, error and receipt are filled for you")
	}
	if len(out.GetFindings()) == 0 {
		c.fail("no findings")
	}
	var notPoolable []string
	for i, f := range out.GetFindings() {
		at := fmt.Sprintf("findings[%d]", i)
		c.kind(at, f)
		switch f.GetKind() {
		case mcv1.AnalysisFinding_PooledEstimate:
			p := f.GetPooledEstimate()
			c.step(at, p.GetStep())
			if !own && p.GetMeasure() != spec.GetSelection().GetMeasure() {
				c.fail("%s: measure %s is not the selection's %s", at, p.GetMeasure(), spec.GetSelection().GetMeasure())
			}
			c.required(at, p.GetEstimate(), p.GetCi95Lower(), p.GetCi95Upper())
			c.studies(at+".rows", p.GetRows())
		case mcv1.AnalysisFinding_Heterogeneity:
			h := f.GetHeterogeneity()
			c.step(at, h.GetStep())
			c.optional(at, h.GetISquared(), h.GetTauSquared(), h.GetPValue())
		case mcv1.AnalysisFinding_Table:
			c.table(at, f.GetTable())
		case mcv1.AnalysisFinding_Narrative:
			for _, m := range braces.FindAllStringSubmatch(f.GetNarrative().GetText(), -1) {
				c.required(at, m[1])
			}
		case mcv1.AnalysisFinding_NotPoolable:
			n := f.GetNotPoolable()
			if len(n.GetReasons()) == 0 {
				c.fail("%s: no reason", at)
			}
			c.studies(at+".studies", n.GetStudies())
			for _, s := range n.GetStudies() {
				notPoolable = append(notPoolable, s.GetRowId())
			}
		}
	}
	if own {
		c.ownSteps(out, results)
	}
	var marked []string
	for _, n := range results.NotPooled {
		marked = append(marked, n.RowID)
	}
	slices.Sort(marked)
	slices.Sort(notPoolable)
	if !slices.Equal(slices.Compact(marked), slices.Compact(notPoolable)) {
		c.fail("the not-poolable findings' rows %q are not the rows the plan marked: %q", notPoolable, marked)
	}
	return errors.Join(c.problems...)
}

type checker struct {
	values, steps map[string]bool
	calls         map[string]*mcv1.AnalysisStep
	problems      []error
}

func (c *checker) fail(format string, args ...any) {
	c.problems = append(c.problems, fmt.Errorf(format, args...))
}

// kind holds a finding to its kind's message alone.
func (c *checker) kind(at string, f *mcv1.AnalysisFinding) {
	set := map[mcv1.AnalysisFinding_Kind]bool{
		mcv1.AnalysisFinding_PooledEstimate: f.GetPooledEstimate() != nil,
		mcv1.AnalysisFinding_Heterogeneity:  f.GetHeterogeneity() != nil,
		mcv1.AnalysisFinding_Table:          f.GetTable() != nil,
		mcv1.AnalysisFinding_Narrative:      f.GetNarrative() != nil,
		mcv1.AnalysisFinding_Inclusion:      f.GetInclusion() != nil,
		mcv1.AnalysisFinding_NotPoolable:    f.GetNotPoolable() != nil,
	}
	if f.GetKind() == mcv1.AnalysisFinding_Unspecified {
		c.fail("%s: no kind", at)
	}
	for kind, has := range set {
		if has != (kind == f.GetKind()) {
			c.fail("%s: kind %s holds that kind's message alone", at, f.GetKind())
			return
		}
	}
}

func (c *checker) step(at, step string) {
	if !c.steps[step] {
		c.fail("%s: step %q is not in the plan", at, step)
	}
}

func (c *checker) required(at string, refs ...string) {
	for _, ref := range refs {
		if !c.values[ref] {
			c.fail("%s: %q is not a value in %s", at, ref, ResultsFile)
		}
	}
}

// optional refs may be empty, as a weight no pool weighed is.
func (c *checker) optional(at string, refs ...string) {
	for _, ref := range refs {
		if ref != "" {
			c.required(at, ref)
		}
	}
}

func (c *checker) studies(at string, rows []*mcv1.AnalysisStudyEstimate) {
	for j, r := range rows {
		where := fmt.Sprintf("%s[%d]", at, j)
		for _, ref := range []string{r.GetEstimate(), r.GetCi95Lower(), r.GetCi95Upper(), r.GetWeight()} {
			c.optional(where, ref)
			if ref != "" && !strings.HasSuffix(ref, "/"+r.GetPaperId()) {
				c.fail("%s: %q does not end in /%s", where, ref, r.GetPaperId())
			}
		}
	}
}

func (c *checker) table(at string, t *mcv1.AnalysisTable) {
	c.step(at, t.GetStep())
	for j, row := range t.GetRows() {
		if len(row.GetCells()) != len(t.GetColumns()) {
			c.fail("%s.rows[%d]: %d cells for %d columns", at, j, len(row.GetCells()), len(t.GetColumns()))
			continue
		}
		for k, cell := range row.GetCells() {
			where := fmt.Sprintf("%s.rows[%d].cells[%d]", at, j, k)
			if t.GetColumns()[k].GetRole() == mcv1.AnalysisTable_Column_Label {
				if cell.GetValue() != "" {
					c.fail("%s: a Label column holds text, not a value", where)
				}
				continue
			}
			c.required(where, cell.GetValue())
		}
	}
}

// planMeasures are the plan's measure values, as the API names them.
var planMeasures = map[string]mcv1.AnalysisMeasure_Kind{
	"odds_ratio": mcv1.AnalysisMeasure_OddsRatio,
	"risk_ratio": mcv1.AnalysisMeasure_RiskRatio,
}

// param is the value of a plan step's named param, empty when it has none.
func param(s *mcv1.AnalysisStep, name string) string {
	for _, p := range s.GetParams() {
		if p.GetName() == name {
			return p.GetValue()
		}
	}
	return ""
}

// ownSteps holds each finding to what its own step computed in results.json:
// a pooled estimate to its pool step's estimate and interval, its rows to the
// papers that step weighed and the effect_sizes step it reads, and its
// measure to that step's; a heterogeneity to its own step's statistics; a
// not-poolable finding's reasons to those its rows carry. Every pool and
// heterogeneity step is reported, and an Inclusion finding is refused: a
// worker bound to one analysis cannot count the topic's papers or candidates.
func (c *checker) ownSteps(out *mcv1.AnalysisUpdateRequest, results *Results) {
	reported := map[string]bool{}
	for i, f := range out.GetFindings() {
		at := fmt.Sprintf("findings[%d]", i)
		switch f.GetKind() {
		case mcv1.AnalysisFinding_Inclusion:
			c.fail("%s: an Inclusion finding is not yours to write: leave the counts of papers and candidates out", at)
		case mcv1.AnalysisFinding_PooledEstimate:
			p := f.GetPooledEstimate()
			if c.calls[p.GetStep()].GetCall() != "pool" {
				c.fail("%s: step %q is not a pool step", at, p.GetStep())
				continue
			}
			reported[p.GetStep()] = true
			c.own(at, p.GetStep(), map[string]string{
				"estimate": p.GetEstimate(), "ci95_lower": p.GetCi95Lower(), "ci95_upper": p.GetCi95Upper(),
			})
			c.poolRows(at, p)
		case mcv1.AnalysisFinding_Heterogeneity:
			h := f.GetHeterogeneity()
			if c.calls[h.GetStep()].GetCall() != "heterogeneity" {
				c.fail("%s: step %q is not a heterogeneity step", at, h.GetStep())
				continue
			}
			reported[h.GetStep()] = true
			c.own(at, h.GetStep(), map[string]string{
				"i_squared": h.GetISquared(), "tau_squared": h.GetTauSquared(), "p_value": h.GetPValue(),
			})
		case mcv1.AnalysisFinding_NotPoolable:
			c.reasons(at, f.GetNotPoolable(), results)
		}
	}
	for _, s := range c.sortedCalls() {
		if (s.GetCall() == "pool" || s.GetCall() == "heterogeneity") && !reported[s.GetStep()] {
			c.fail("%s step %q has no finding: report it", s.GetCall(), s.GetStep())
		}
	}
}

func (c *checker) sortedCalls() []*mcv1.AnalysisStep {
	var all []*mcv1.AnalysisStep
	for _, s := range c.calls {
		all = append(all, s)
	}
	slices.SortFunc(all, func(a, b *mcv1.AnalysisStep) int { return strings.Compare(a.GetStep(), b.GetStep()) })
	return all
}

// own holds each named field to "<step>/<name>".
func (c *checker) own(at, step string, fields map[string]string) {
	for name, got := range fields {
		if want := step + "/" + name; got != want {
			c.fail("%s: %s is %q, not %q, step %s's own", at, name, got, want, step)
		}
	}
}

// poolRows holds a pooled estimate's measure and rows to its pool step and
// the effect_sizes step it reads.
func (c *checker) poolRows(at string, p *mcv1.AnalysisPooledEstimate) {
	step := p.GetStep()
	source := param(c.calls[step], "effect_sizes")
	if want, ok := planMeasures[param(c.calls[source], "measure")]; ok && p.GetMeasure() != want {
		c.fail("%s: measure %s is not %s, the measure of step %s that %s reads", at, p.GetMeasure(), want, source, step)
	}
	weighed := map[string]bool{}
	prefix := step + "/weight/"
	for ref := range c.values {
		if paper, ok := strings.CutPrefix(ref, prefix); ok {
			weighed[paper] = true
		}
	}
	listed := map[string]bool{}
	for j, r := range p.GetRows() {
		where := fmt.Sprintf("%s.rows[%d]", at, j)
		paper := r.GetPaperId()
		if listed[paper] {
			c.fail("%s: paper %q is listed twice", where, paper)
		}
		listed[paper] = true
		if !weighed[paper] {
			c.fail("%s: step %s did not weigh paper %q", where, step, paper)
		}
		for name, got := range map[string]string{
			"estimate": r.GetEstimate(), "ci95Lower": r.GetCi95Lower(), "ci95Upper": r.GetCi95Upper(), "weight": r.GetWeight(),
		} {
			want := map[string]string{
				"estimate":  source + "/estimate/" + paper,
				"ci95Lower": source + "/ci95_lower/" + paper,
				"ci95Upper": source + "/ci95_upper/" + paper,
				"weight":    prefix + paper,
			}[name]
			if got != want {
				c.fail("%s: %s is %q, not %q", where, name, got, want)
			}
		}
	}
	for _, paper := range slices.Sorted(maps.Keys(weighed)) {
		if !listed[paper] {
			c.fail("%s: step %s weighed paper %q: list its row", at, step, paper)
		}
	}
}

// reasons holds a not-poolable finding's reasons to those the plan's
// not_poolable steps gave its rows.
func (c *checker) reasons(at string, n *mcv1.AnalysisNotPoolable, results *Results) {
	rows := map[string]bool{}
	for _, s := range n.GetStudies() {
		rows[s.GetRowId()] = true
	}
	want := map[string]bool{}
	for _, np := range results.NotPooled {
		if rows[np.RowID] {
			want[np.Reason] = true
		}
	}
	got := map[string]bool{}
	for _, r := range n.GetReasons() {
		got[r.String()] = true
	}
	if !maps.Equal(want, got) {
		c.fail("%s: reasons %v are not the plan's for its rows: %v", at, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}
