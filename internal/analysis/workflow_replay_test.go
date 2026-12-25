package analysis

import (
	"path/filepath"
	"testing"

	"go.temporal.io/sdk/worker"
)

// replayID is the workflow id the replayer runs every history as, and so the
// id each is recorded under: a Conversation names its answerer from it.
const replayID = "ReplayId"

// Histories come from TestRecord.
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
			Register(replayer)
			if err := replayer.ReplayWorkflowHistoryFromJSONFile(nil, file); err != nil {
				t.Fatal(err)
			}
		})
	}
}
