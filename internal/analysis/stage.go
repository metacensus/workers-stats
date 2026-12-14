package analysis

import (
	"bytes"
	"crypto/sha256"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"google.golang.org/protobuf/encoding/protojson"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

// The files Prepare stages, relative to the sandbox's /workspace, and the
// directory stats-run writes results.json into.
const (
	PlanFile      = "plan.json"
	RowsFile      = "inputs/rows.csv"
	ChecksumsFile = "inputs.sha256"
	OutDir        = "out"
	ResultsFile   = OutDir + "/results.json"

	// rowsInput is RowsFile as a plan's effect_sizes step names it.
	rowsInput = "rows.csv"

	// MaxFileBytes is the most a file crosses into or out of a sandbox.
	MaxFileBytes = 1 << 20
)

// Row is one study's row as stats-run reads it: its arms' events and totals.
type Row struct {
	RowID, PaperID                  string
	TreatmentEvents, TreatmentTotal uint64
	ControlEvents, ControlTotal     uint64
}

// Plan is the spec's plan as stats-run reads it: a JSON list of its steps in
// protojson form, indented, the same bytes for the same steps in any build.
// It refuses an effect_sizes step that reads another input than RowsFile.
func Plan(spec *mcv1.AnalysisSpec) ([]byte, error) {
	steps := make([]json.RawMessage, 0, len(spec.GetPlan()))
	for _, s := range spec.GetPlan() {
		if s.GetCall() == "effect_sizes" {
			for _, p := range s.GetParams() {
				if p.GetName() == "input" && p.GetValue() != rowsInput {
					return nil, fmt.Errorf("step %s reads %s; the staged rows are %s", s.GetStep(), p.GetValue(), rowsInput)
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
	out, err := json.MarshalIndent(steps, "", "  ")
	if err != nil {
		return nil, err
	}
	return sized(PlanFile, append(out, '\n'))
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
	return sized(RowsFile, out.Bytes())
}

// Checksums is sha256sum's check file for files, by path.
func Checksums(files map[string][]byte) []byte {
	var out bytes.Buffer
	for _, path := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&out, "%x  %s\n", sha256.Sum256(files[path]), path)
	}
	return out.Bytes()
}

func sized(path string, data []byte) ([]byte, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%s is %d bytes, over the %d a sandbox file holds", path, len(data), MaxFileBytes)
	}
	return data, nil
}

func count(n uint64) string { return strconv.FormatUint(n, 10) }
