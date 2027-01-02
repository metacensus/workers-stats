package analysis

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/workers/config"
	"github.com/metacensus/workers-stats/internal/record"
)

// Histories come from TestRecord, each replayed as the id it was recorded
// under, by a worker that reads no model config and by one that reads one.
func TestReplay(t *testing.T) {
	files, err := filepath.Glob("testdata/replay/*/*.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no recorded histories under testdata/replay")
	}
	// The histories of a run whose model a config chose, or routed nowhere.
	for _, chosen := range []string{
		"testdata/replay/AnalyzeTopicPython/completed-chosen.json",
		"testdata/replay/AnalyzeTopicPython/completed-chosen-rc23.json",
		"testdata/replay/AnswerSpecPython/replied-chosen.json",
		"testdata/replay/AnalyzeTopicPython/failed-on-no-route.json",
	} {
		if !slices.Contains(files, chosen) {
			t.Errorf("%s is not recorded", chosen)
		}
	}
	for _, file := range files {
		for _, models := range []Models{{}, {Chosen: true}} {
			t.Run(fmt.Sprintf("%s/chosen=%t", file, models.Chosen), func(t *testing.T) {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				history, err := client.HistoryFromJSON(bytes.NewReader(data), client.HistoryJSONOptions{})
				if err != nil {
					t.Fatal(err)
				}
				replayer := worker.NewWorkflowReplayer()
				Register(replayer, &config.Config{}, models)
				operant.Register(replayer, &config.Config{}, PrepareProject())
				if err := replayer.ReplayWorkflowHistoryWithOptions(nil, history, worker.ReplayWorkflowHistoryOptions{
					OriginalExecution: workflow.Execution{ID: record.ID},
				}); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}
