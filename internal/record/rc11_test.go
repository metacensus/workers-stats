package record_test

import (
	"os"
	"path/filepath"
	"testing"

	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/api/temporalproto"
	"go.temporal.io/sdk/converter"
)

// Every -rc11 history was recorded over the library's transcript and budget.
func TestHistories_rc11Versions(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "*", "testdata", "replay", "*", "*-rc11.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no -rc11 histories")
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
			for id, want := range map[string]int{"transcript-v1": 1, "budget-v1": 3} {
				if got[id] != want {
					t.Errorf("%s is version %d, want %d", id, got[id], want)
				}
			}
		})
	}
}
