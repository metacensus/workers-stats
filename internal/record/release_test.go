package record_test

import (
	"os"
	"path/filepath"
	"testing"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/temporalproto"
	"go.temporal.io/sdk/converter"
)

// Every history named for a library release holds that release's markers:
// rc11's transcript and budget, and rc18's ledger, grant, close, closing,
// revive, deliver and model choice beside them, and rc21's budget at version 4,
// sub termination and budget crossing, and rc23's model calls, route timeout
// and route move; model-clearance-v1 is read only where a run continued as new
// holds a pinned choice, which no recorded history does.
func TestHistories_releaseVersions(t *testing.T) {
	rc11 := map[string]int{"transcript-v1": 1, "budget-v1": 3}
	rc18 := map[string]int{"transcript-v1": 1, "budget-v1": 3, "ledger-v1": 1, "grant-v1": 1, "close-v1": 1, "closing-v1": 1, "revive-v1": 1, "deliver-v1": 1, "model-choice-v1": 1}
	rc21 := map[string]int{"transcript-v1": 1, "budget-v1": 4, "ledger-v1": 1, "grant-v1": 1, "close-v1": 1, "closing-v1": 1, "revive-v1": 1, "deliver-v1": 1, "model-choice-v1": 1, "sub-terminated": 1, "budget-crossing": 1}
	rc23 := map[string]int{"transcript-v1": 1, "budget-v1": 4, "ledger-v1": 1, "grant-v1": 1, "close-v1": 1, "closing-v1": 1, "revive-v1": 1, "deliver-v1": 1, "model-choice-v1": 1, "sub-terminated": 1, "budget-crossing": 1, "model-calls-v1": 1, "route-timeout-v1": 1, "route-move-v1": 1}
	for release, want := range map[string]map[string]int{"rc11": rc11, "rc18": rc18, "rc21": rc21, "rc23": rc23} {
		files, err := filepath.Glob(filepath.Join("..", "*", "testdata", "replay", "*", "*-"+release+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no -%s histories", release)
		}
		for _, file := range files {
			t.Run(file, func(t *testing.T) {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var h historypb.History
				opts := temporalproto.CustomJSONUnmarshalOptions{}
				if err := opts.Unmarshal(data, &h); err != nil {
					t.Fatal(err)
				}
				got := map[string]int{}
				for _, e := range h.GetEvents() {
					marker := e.GetMarkerRecordedEventAttributes()
					if marker.GetMarkerName() != "Version" {
						continue
					}
					details := marker.GetDetails()
					var id string
					var version int
					dc := converter.GetDefaultDataConverter()
					if err := dc.FromPayloads(details["change-id"], &id); err != nil {
						t.Fatal(err)
					}
					if err := dc.FromPayloads(details["version"], &version); err != nil {
						t.Fatal(err)
					}
					got[id] = version
				}
				for id, v := range want {
					if got[id] != v {
						t.Errorf("%s is version %d, want %d", id, got[id], v)
					}
				}
			})
		}
	}
}
