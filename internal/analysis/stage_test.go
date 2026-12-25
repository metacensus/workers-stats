package analysis

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
)

func TestPlan(t *testing.T) {
	tests := []struct {
		name  string
		spec  func(*mcv1.AnalysisSpec)
		error string
		cause error // what the error wraps; none when unset
	}{
		{name: "success - the fixture's steps"},
		{
			name:  "error - an input other than the staged rows",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan[0].Params[0].Value = "bcg.csv" },
			error: "step s1 of the plan reads bcg.csv, which is not the studies' rows",
			cause: errOtherInput,
		},
		{
			name: "error - over the file cap",
			spec: func(s *mcv1.AnalysisSpec) {
				s.Plan[1].Why = strings.Repeat("x", handle.MaxFileBytes)
			},
			error: "over the 1048576",
			cause: errTooLarge,
		},
		{
			name:  "error - a step protojson cannot marshal wraps no cause a change fixes",
			spec:  func(s *mcv1.AnalysisSpec) { s.Plan[1].Why = "\xff" },
			error: "invalid UTF-8",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := fixtureSpec(t)
			if tt.spec != nil {
				tt.spec(spec)
			}
			got, err := Plan(spec.GetPlan())
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				for _, cause := range []error{errOtherInput, errTooLarge} {
					require.Equal(t, cause == tt.cause, errors.Is(err, cause), "wraps %v", cause)
				}
				return
			}
			require.NoError(t, err)
			var want, have any
			require.NoError(t, json.Unmarshal([]byte(strings.ReplaceAll(string(read(t, "plan.json")), "bcg.csv", rowsInput)), &want))
			require.NoError(t, json.Unmarshal(got, &have))
			require.Equal(t, want, have)
			again, err := Plan(fixtureSpec(t).GetPlan())
			require.NoError(t, err)
			require.Equal(t, got, again)
		})
	}
}

func TestRowsCSV(t *testing.T) {
	got, err := RowsCSV(fixtureRows(t))
	require.NoError(t, err)
	require.Equal(t, string(read(t, "inputs/bcg.csv")), string(got))
}

func TestChecksums(t *testing.T) {
	got := Checksums(map[string][]byte{RowsFile: []byte("b"), PlanFile: []byte("a")})
	require.Equal(t,
		"3e23e8160039594a33894f6564e1b1348bbd7a0088d42c4acb73eeaed59c009d  inputs/rows.csv\n"+
			"ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb  plan.json\n",
		string(got))
}

// needsUV skips where uv is not installed, and fails in CI: stats-run runs
// under uv.
func needsUV(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("uv"); err == nil {
		return
	}
	const why = "stats-run runs under uv, which is not on PATH"
	if os.Getenv("CI") != "" {
		t.Fatal(why)
	}
	t.Skip(why) //nolint:forbidigo // the gate itself: it skips only outside CI.
}

// TestStagedFilesRun runs stats-run over what Prepare stages, so the Go
// staging and the Python runner agree on the files between them.
func TestStagedFilesRun(t *testing.T) {
	needsUV(t)
	dir := t.TempDir()
	plan, err := Plan(fixtureSpec(t).GetPlan())
	require.NoError(t, err)
	rows, err := RowsCSV(fixtureRows(t))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "inputs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, PlanFile), plan, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, RowsFile), rows, 0o644))

	stats, err := filepath.Abs(filepath.Join("..", "..", "stats"))
	require.NoError(t, err)
	run := exec.Command("uv", "run", "--directory", stats, "--frozen", "stats-run",
		filepath.Join(dir, PlanFile), filepath.Join(dir, "inputs"), filepath.Join(dir, OutDir))
	out, err := run.CombinedOutput()
	require.NoError(t, err, string(out))

	got, err := os.ReadFile(filepath.Join(dir, ResultsFile))
	require.NoError(t, err)
	require.Equal(t, string(read(t, "results.json")), string(got))
}
