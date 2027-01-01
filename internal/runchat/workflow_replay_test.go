package runchat

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/metacensus/library-agents/lib/workers/config"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/record"
)

// Histories come from TestRecord, each replayed as the id it was recorded
// under. The replayer registers both workers' workflows.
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
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			history, err := client.HistoryFromJSON(bytes.NewReader(data), client.HistoryJSONOptions{})
			if err != nil {
				t.Fatal(err)
			}
			replayer := worker.NewWorkflowReplayer()
			analysis.Register(replayer, &config.Config{}, analysis.Models{})
			Register(replayer, &config.Config{})
			if err := replayer.ReplayWorkflowHistoryWithOptions(nil, history, worker.ReplayWorkflowHistoryOptions{
				OriginalExecution: workflow.Execution{ID: record.ID},
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
