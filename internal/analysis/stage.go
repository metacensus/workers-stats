package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// The files Prepare stages, relative to the sandbox's /workspace, and the
// directory stats-run writes results.json into.
const (
	PlanFile      = "plan.json"
	RowsFile      = "inputs/" + rowsInput
	ChecksumsFile = "inputs.sha256"
	OutDir        = "out"
	ResultsFile   = OutDir + "/results.json"

	// rowsInput is RowsFile as a plan's effect_sizes step names it.
	rowsInput = "rows.csv"
)

// Row is one study's row as stats-run reads it: its arms' events and totals.
type Row struct {
	RowID, PaperID                  string
	TreatmentEvents, TreatmentTotal uint64
	ControlEvents, ControlTotal     uint64
}

// errOtherInput and errTooLarge are what Plan's refusals a change to the
// plan fixes wrap; any other error Plan returns is a fault.
var (
	errOtherInput = errors.New("a step reads another input")
	errTooLarge   = errors.New("over the size an analysis holds")
)

// planRefusal is an error's text with the cause a caller tells it by.
type planRefusal struct {
	text  string
	cause error
}

func (r planRefusal) Error() string { return r.text }
func (r planRefusal) Unwrap() error { return r.cause }

// Plan is a plan as stats-run reads it: a JSON list of its steps in
// protojson form, indented, the same bytes for the same steps in any build.
// It refuses an effect_sizes step that reads another input than RowsFile.
func Plan(plan []*mcv1.AnalysisStep) ([]byte, error) {
	steps := make([]json.RawMessage, 0, len(plan))
	for _, s := range plan {
		if s.GetCall() == "effect_sizes" {
			for _, p := range s.GetParams() {
				if p.GetName() == "input" && p.GetValue() != rowsInput {
					return nil, planRefusal{fmt.Sprintf("step %s of the plan reads %s, which is not the studies' rows", s.GetStep(), p.GetValue()), errOtherInput}
				}
			}
		}
		// protojson varies its spacing by build; compacting fixes it.
		raw, err := protojson.Marshal(s)
		if err != nil {
			return nil, err
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			return nil, err
		}
		steps = append(steps, compact.Bytes())
	}
	//workflowcheck:ignore MarshalIndent of a slice of raw messages walks no map: the same steps give the same bytes.
	out, err := json.MarshalIndent(steps, "", "  ")
	if err != nil {
		return nil, err
	}
	return sized("the plan", append(out, '\n'))
}

// RowsCSV is rows in stats-run's columns, one study each, in the spec's
// study order.
func RowsCSV(rows []Row) ([]byte, error) {
	var out bytes.Buffer
	w := csv.NewWriter(&out)
	records := [][]string{{"row_id", "paper_id", "treatment_events", "treatment_total", "control_events", "control_total"}}
	for _, r := range rows {
		records = append(records, []string{r.RowID, r.PaperID, count(r.TreatmentEvents), count(r.TreatmentTotal), count(r.ControlEvents), count(r.ControlTotal)})
	}
	if err := w.WriteAll(records); err != nil {
		return nil, err
	}
	return sized("the table of studies", out.Bytes())
}

// Checksums is sha256sum's check file for files, by path.
func Checksums(files map[string][]byte) []byte {
	var out bytes.Buffer
	//workflowcheck:ignore the keys are sorted before they are read, and Fprintf formats no pointer.
	for _, path := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&out, "%x  %s\n", sha256.Sum256(files[path]), path)
	}
	return out.Bytes()
}

func sized(what string, data []byte) ([]byte, error) {
	if len(data) > handle.MaxFileBytes {
		return nil, planRefusal{fmt.Sprintf("%s is %d bytes, over the %d an analysis can hold", what, len(data), handle.MaxFileBytes), errTooLarge}
	}
	return data, nil
}

func count(n uint64) string { return strconv.FormatUint(n, 10) }
