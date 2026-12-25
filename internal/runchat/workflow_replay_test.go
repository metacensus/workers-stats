package runchat

import (
	"path/filepath"
	"testing"

	"go.temporal.io/sdk/worker"

	"github.com/metacensus/workers-stats/internal/analysis"
)

// Histories come from TestRecord. The replayer registers both workers'
// workflows.
func TestReplay(t *testing.T) {
	files, err := filepath.Glob("testdata/replay/*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no recorded histories under testdata/replay")
	}
	for _, file := range files {
		t.Run(file, func(t *testing.T) {
			replayer := worker.NewWorkflowReplayer()
			analysis.Register(replayer)
			Register(replayer)
			if err := replayer.ReplayWorkflowHistoryFromJSONFile(nil, file); err != nil {
				t.Fatal(err)
			}
		})
	}
}
