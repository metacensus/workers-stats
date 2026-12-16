package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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
// the library, one fit of the spec's revision at now, and every value.
func Receipt(rows []byte, results *Results, revision uint32, now time.Time) *mcv1.AnalysisReceipt {
	values := make([]*mcv1.AnalysisReceipt_Value, len(results.Values))
	for i, v := range results.Values {
		values[i] = &mcv1.AnalysisReceipt_Value{Ref: v.Ref, Value: v.Value}
	}
	return &mcv1.AnalysisReceipt{
		Manifest: fmt.Sprintf("sha256:%x", sha256.Sum256(rows)),
		Library:  results.Library,
		// The plan was confirmed before any number existed.
		Fits:   []*mcv1.AnalysisReceipt_Fit{{SpecRevision: revision, Time: timestamppb.New(now)}},
		Values: values,
	}
}

// braces is a narrative's reference: "{s2/estimate}".
var braces = regexp.MustCompile(`\{([^{}]+)\}`)

// Check answers every way the agent's output fails the run it cites, each a
// line the agent can act on; nil when it holds. The agent sets findings
// alone: After fills the rest.
func Check(out *mcv1.AnalysisUpdateRequest, spec *mcv1.AnalysisSpec, results *Results) error {
	c := &checker{
		values: map[string]bool{},
		steps:  map[string]bool{},
	}
	for _, v := range results.Values {
		c.values[v.Ref] = true
	}
	for _, s := range spec.GetPlan() {
		c.steps[s.GetStep()] = true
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
			c.studies(at, p.GetRows())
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
			c.studies(at, n.GetStudies())
			for _, s := range n.GetStudies() {
				notPoolable = append(notPoolable, s.GetRowId())
			}
		}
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

// studies holds each row's refs to its own paper's values, which end in its paperId.
func (c *checker) studies(at string, rows []*mcv1.AnalysisStudyEstimate) {
	for j, r := range rows {
		where := fmt.Sprintf("%s.rows[%d]", at, j)
		refs := []string{r.GetEstimate(), r.GetCi95Lower(), r.GetCi95Upper(), r.GetWeight()}
		c.optional(where, refs...)
		for _, ref := range refs {
			if ref != "" && !strings.HasSuffix(ref, "/"+r.GetPaperId()) {
				c.fail("%s: %q is not paper %q's value; a row cites only refs ending in /%s", where, ref, r.GetPaperId(), r.GetPaperId())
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
