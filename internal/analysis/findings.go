package analysis

import (
	"bytes"
	"cmp"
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
	//workflowcheck:ignore decoding the same bytes into a struct gives the same value.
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

// holds is what Check holds the findings to beyond the run they cite.
type holds struct {
	// ownStep holds each finding to what its own step computed.
	ownStep bool
	// narrative holds a narrative to the plan's pooling method and to each
	// pool step's estimate.
	narrative bool
}

// Check answers every way the agent's output fails the run it cites, each a
// line the agent can act on; nil when it holds. The agent sets findings
// alone: After fills the rest.
func Check(out *mcv1.AnalysisUpdateRequest, spec *mcv1.AnalysisSpec, results *Results, h holds) error {
	c := &checker{
		values:  map[string]bool{},
		results: results,
		calls:   map[string]*mcv1.AnalysisStep{},
	}
	for _, v := range results.Values {
		c.values[v.Ref] = true
	}
	for _, s := range spec.GetPlan() {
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
			if p.GetMeasure() != spec.GetSelection().GetMeasure() {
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
			if h.narrative {
				c.narrative(at, f.GetNarrative().GetText())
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
	if h.ownStep {
		c.ownSteps(spec, out, results)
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
	values   map[string]bool
	results  *Results
	calls    map[string]*mcv1.AnalysisStep
	problems []error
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
	//workflowcheck:ignore every mismatch fails with the same message, naming f's kind and not the key the loop reached.
	for kind, has := range set {
		if has != (kind == f.GetKind()) {
			c.fail("%s: kind %s holds that kind's message alone", at, f.GetKind())
			return
		}
	}
}

func (c *checker) step(at, step string) {
	if c.calls[step] == nil {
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

// param is the value of a plan step's named param, empty when it has none.
func param(s *mcv1.AnalysisStep, name string) string {
	for _, p := range s.GetParams() {
		if p.GetName() == name {
			return p.GetValue()
		}
	}
	return ""
}

// methodPhrases is each pooling method as a narrative names it, lowercased,
// with - and _ read as spaces.
var methodPhrases = map[string]string{
	"fixed effect":  "fixed_effect",
	"random effect": "random_effects",
}

// narrative holds a narrative naming pooling methods to name one the plan's
// pool steps use, and a narrative citing a pool step's interval to that
// step's estimate.
//
//workflowcheck:ignore its range over a map builds a set, and it reads every map in order through sorted keys.
func (c *checker) narrative(at, text string) {
	methods := map[string]bool{}
	for _, s := range c.calls {
		if s.GetCall() == "pool" {
			// random_effects is the method's default, as plan.py gives it.
			methods[cmp.Or(param(s, "method"), "random_effects")] = true
		}
	}
	read := strings.NewReplacer("-", " ", "_", " ").Replace(strings.ToLower(text))
	var named []string
	planned := false
	for _, phrase := range slices.Sorted(maps.Keys(methodPhrases)) {
		if strings.Contains(read, phrase) {
			named = append(named, phrase)
			planned = planned || methods[methodPhrases[phrase]]
		}
	}
	if len(named) > 0 && !planned {
		if len(methods) == 0 {
			c.fail("%s: the narrative names %s pooling, but the plan pools nothing: name no pooling method", at, strings.Join(named, " and "))
			return
		}
		var used []string
		for _, m := range slices.Sorted(maps.Keys(methods)) {
			used = append(used, strings.ReplaceAll(m, "_", " "))
		}
		c.fail("%s: the narrative names %s pooling, but the plan pools by %s: name the plan's method", at, strings.Join(named, " and "), strings.Join(used, " and "))
	}
	cited := map[string]bool{}
	var pools []string
	for _, m := range braces.FindAllStringSubmatch(text, -1) {
		cited[m[1]] = true
		step, value, _ := strings.Cut(m[1], "/")
		if (value == "ci95_lower" || value == "ci95_upper") && c.calls[step].GetCall() == "pool" && !slices.Contains(pools, step) {
			pools = append(pools, step)
		}
	}
	for _, step := range pools {
		if !cited[step+"/estimate"] {
			c.fail("%s: the narrative cites step %s but not its estimate, {%[2]s/estimate}: state the pooled ratio", at, step)
		}
	}
}

// ownSteps holds each finding to what its own step computed in results.json.
// An Inclusion finding is refused: a worker bound to one analysis cannot
// count the topic's papers or candidates.
func (c *checker) ownSteps(spec *mcv1.AnalysisSpec, out *mcv1.AnalysisUpdateRequest, results *Results) {
	reported := map[string]bool{}
	report := func(at, step, call string) bool {
		switch {
		case c.calls[step].GetCall() != call:
			c.fail("%s: step %q is not a %s step", at, step, call)
			return false
		case reported[step]:
			c.fail("%s: step %q is reported twice", at, step)
			return false
		}
		reported[step] = true
		return true
	}
	for i, f := range out.GetFindings() {
		at := fmt.Sprintf("findings[%d]", i)
		switch f.GetKind() {
		case mcv1.AnalysisFinding_Inclusion:
			c.fail("%s: an Inclusion finding is not yours to write: leave the counts of papers and candidates out", at)
		case mcv1.AnalysisFinding_PooledEstimate:
			p := f.GetPooledEstimate()
			if !report(at, p.GetStep(), "pool") {
				continue
			}
			c.cite(at, "estimate", p.GetEstimate(), p.GetStep()+"/estimate")
			c.cite(at, "ci95_lower", p.GetCi95Lower(), p.GetStep()+"/ci95_lower")
			c.cite(at, "ci95_upper", p.GetCi95Upper(), p.GetStep()+"/ci95_upper")
			c.poolRows(at, p)
		case mcv1.AnalysisFinding_Heterogeneity:
			h := f.GetHeterogeneity()
			if !report(at, h.GetStep(), "heterogeneity") {
				continue
			}
			c.cite(at, "i_squared", h.GetISquared(), h.GetStep()+"/i_squared")
			c.cite(at, "tau_squared", h.GetTauSquared(), h.GetStep()+"/tau_squared")
			c.cite(at, "p_value", h.GetPValue(), h.GetStep()+"/p_value")
		case mcv1.AnalysisFinding_NotPoolable:
			c.reasons(at, f.GetNotPoolable(), results)
		}
	}
	for _, s := range spec.GetPlan() {
		if (s.GetCall() == "pool" || s.GetCall() == "heterogeneity") && !reported[s.GetStep()] {
			c.fail("%s step %q has no finding: report it", s.GetCall(), s.GetStep())
		}
	}
}

// cite holds a reference to the one its step computed.
func (c *checker) cite(at, name, got, want string) {
	if got != want {
		c.fail("%s: %s is %q, not %q", at, name, got, want)
	}
}

// poolRows holds a pooled estimate's rows to the papers its pool step
// weighed and the effect_sizes step it reads.
func (c *checker) poolRows(at string, p *mcv1.AnalysisPooledEstimate) {
	step := p.GetStep()
	source := param(c.calls[step], "effect_sizes")
	prefix := step + "/weight/"
	var weighed []string
	for _, v := range c.results.Values {
		if paper, ok := strings.CutPrefix(v.Ref, prefix); ok {
			weighed = append(weighed, paper)
		}
	}
	listed := map[string]bool{}
	for j, r := range p.GetRows() {
		where := fmt.Sprintf("%s.rows[%d]", at, j)
		paper := r.GetPaperId()
		switch {
		case listed[paper]:
			c.fail("%s: paper %q is listed twice", where, paper)
		case !slices.Contains(weighed, paper):
			c.fail("%s: step %s did not weigh paper %q", where, step, paper)
		}
		listed[paper] = true
		c.cite(where, "estimate", r.GetEstimate(), source+"/estimate/"+paper)
		c.cite(where, "ci95_lower", r.GetCi95Lower(), source+"/ci95_lower/"+paper)
		c.cite(where, "ci95_upper", r.GetCi95Upper(), source+"/ci95_upper/"+paper)
		c.cite(where, "weight", r.GetWeight(), prefix+paper)
	}
	for _, paper := range weighed {
		if !listed[paper] {
			c.fail("%s: step %s weighed paper %q: list its row", at, step, paper)
		}
	}
}

// reasons holds the reasons of a not-poolable finding that lists studies to
// those results.json gives its rows. One listing none, such as a declined
// question, keeps its own.
func (c *checker) reasons(at string, n *mcv1.AnalysisNotPoolable, results *Results) {
	if len(n.GetStudies()) == 0 {
		return
	}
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
	//workflowcheck:ignore maps.Equal's answer is order-free, and the keys it reports are sorted.
	if !maps.Equal(want, got) {
		c.fail("%s: reasons %v are not the plan's for its rows: %v", at, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}
