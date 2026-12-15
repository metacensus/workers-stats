package analysis

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

func number(s string) *mcv1.Value { return &mcv1.Value{Kind: mcv1.Value_Number, Number: s} }

func quantity(s string) *mcv1.Value {
	return &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{AsPrinted: s, Scale: "count", Value: s}}
}

// armRow is an arm row holding its events and total.
func armRow(key string, events, total *mcv1.Value) *mcv1.ResultRow {
	return &mcv1.ResultRow{Entity: "arm", Key: key, Cells: []*mcv1.ResultCell{
		{Field: "n_events", Values: []*mcv1.Value{events}},
		{Field: "n_total", Values: []*mcv1.Value{total}},
	}}
}

// countsSpec is two studies, each a pair of arm rows in run:1 at schema v2.
func countsSpec() *mcv1.AnalysisSpec {
	return &mcv1.AnalysisSpec{
		TopicId: "topic:t",
		Selection: &mcv1.AnalysisSelection{
			RunId: "run:1", SchemaVersion: "v2",
			Counts: &mcv1.AnalysisCounts{Events: "n_events", Total: "n_total"},
		},
		Comparability: &mcv1.AnalysisComparability{Studies: []*mcv1.AnalysisComparability_Study{
			{PaperId: "paper-a", ExposedRowId: "a-exp", ComparatorRowId: "a-cmp"},
			{PaperId: "paper-b", ExposedRowId: "b-exp", ComparatorRowId: "b-cmp"},
		}},
	}
}

// countsResults is countsSpec's results, by paper: the events as numbers,
// the totals as quantities.
func countsResults() map[string][]*mcv1.Result {
	return map[string][]*mcv1.Result{
		"paper-a": {{Id: "result:a", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			armRow("a-exp", number("3"), quantity("100")),
			armRow("a-cmp", number("7"), quantity("98")),
		}}},
		"paper-b": {{Id: "result:b", PaperId: "paper-b", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			{Entity: "study", Key: "b-study"},
			armRow("b-exp", number("0"), number("40")),
			armRow("b-cmp", quantity("2"), number("41")),
		}}},
	}
}

func TestResultRows_Rows(t *testing.T) {
	want := []Row{
		{RowID: "a-exp", PaperID: "paper-a", TreatmentEvents: 3, TreatmentTotal: 100, ControlEvents: 7, ControlTotal: 98},
		{RowID: "b-exp", PaperID: "paper-b", TreatmentEvents: 0, TreatmentTotal: 40, ControlEvents: 2, ControlTotal: 41},
	}
	tests := []struct {
		name    string
		spec    func(*mcv1.AnalysisSpec)
		results func(map[string][]*mcv1.Result)
		// status, when set, is every call's answer.
		status   int
		want     []Row
		wantGets []string
		kind     string // a non-retryable error's type
		error    string
		// hidden is a value the error must not carry.
		hidden string
	}{
		{name: "success - each study's arm rows' counts", want: want, wantGets: []string{"result:a", "result:b"}},
		{
			name: "success - a result at another schema version is not read",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a1", PaperId: "paper-a", SchemaVersion: "v1", Rows: []*mcv1.ResultRow{
					armRow("a-exp", number("5"), number("5")),
				}})
			},
			want:     want,
			wantGets: []string{"result:a", "result:b"},
		},
		{
			name:  "error - a selection without counts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Counts = nil },
			kind:  "RowsNotCounts",
			error: "stats-run pools from counts; the selection sets none",
		},
		{
			name:    "error - an arm row not in the results",
			results: func(r map[string][]*mcv1.Result) { r["paper-b"][0].Rows = r["paper-b"][0].Rows[:2] },
			kind:    "RowsNotStudies",
			error:   `study b-exp of paper-b: 0 rows "b-cmp" in run run:1 at schema v2, not one`,
		},
		{
			name: "error - two rows for one key",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a2", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
					armRow("a-exp", number("3"), number("100")),
				}})
			},
			kind:  "RowsNotStudies",
			error: `study a-exp of paper-a: 2 rows "a-exp"`,
		},
		{
			name:    "error - a missing cell",
			results: func(r map[string][]*mcv1.Result) { r["paper-a"][0].Rows[1].Cells = r["paper-a"][0].Rows[1].Cells[:1] },
			kind:    "RowsNotStudies",
			error:   "row a-cmp of paper-a: field n_total holds no one non-negative integer",
		},
		{
			name:    "error - a decimal count",
			results: func(r map[string][]*mcv1.Result) { r["paper-a"][0].Rows[0].Cells[0].Values[0] = number("2.5") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events holds no one non-negative integer",
			hidden:  "2.5",
		},
		{
			name:    "error - a negative count",
			results: func(r map[string][]*mcv1.Result) { r["paper-a"][0].Rows[0].Cells[0].Values[0] = number("-4") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events",
			hidden:  "-4",
		},
		{
			name: "error - a printed range",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"][0].Rows[0].Cells[1].Values[0] = &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{
					AsPrinted: "90-110", Lower: &mcv1.ValueBound{Value: "90"}, Upper: &mcv1.ValueBound{Value: "110"},
				}}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_total",
		},
		{
			name: "error - two values in a cell",
			results: func(r map[string][]*mcv1.Result) {
				cell := r["paper-a"][0].Rows[0].Cells[0]
				cell.Values = append(cell.Values, number("4"))
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events",
		},
		{
			name: "error - a count as text",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"][0].Rows[0].Cells[0].Values[0] = &mcv1.Value{Kind: mcv1.Value_Text, Text: "3"}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events",
		},
		{
			name:   "error - a refusal does not retry, typed by its code",
			status: http.StatusForbidden,
			kind:   "not_admitted",
			error:  "403 not_admitted",
		},
		{
			name:   "error - a server error retries",
			status: http.StatusBadGateway,
			error:  "502",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := countsSpec()
			if tt.spec != nil {
				tt.spec(spec)
			}
			results := countsResults()
			if tt.results != nil {
				tt.results(results)
			}
			var gets []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(`{"error": "no", "code": "not_admitted"}`))
					return
				}
				var answer proto.Message
				if id, ok := strings.CutPrefix(r.URL.Path, "/metacensus/api/v1/topic/topic:t/run/run:1/result/"); ok {
					gets = append(gets, id)
					for _, paper := range results {
						for _, res := range paper {
							if res.GetId() == id {
								answer = res
							}
						}
					}
				} else {
					list := &mcv1.ResultList{}
					for _, res := range results[r.URL.Query().Get("paperId")] {
						list.Items = append(list.Items, &mcv1.ResultSummary{Id: res.GetId(), PaperId: res.GetPaperId(), SchemaVersion: res.GetSchemaVersion(), Rows: uint32(len(res.GetRows()))})
					}
					answer = list
				}
				data, err := protojson.Marshal(answer)
				require.NoError(t, err)
				_, _ = w.Write(data)
			}))
			defer s.Close()
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))

			got, err := ResultRows{API: &api.Client{BaseURL: s.URL, TokenFile: token, HTTP: s.Client()}}.Rows(context.Background(), spec)

			if tt.error == "" {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
				require.Equal(t, tt.wantGets, gets)
				return
			}
			require.ErrorContains(t, err, tt.error)
			if tt.hidden != "" {
				require.NotContains(t, err.Error(), tt.hidden)
			}
			var app *temporal.ApplicationError
			if tt.kind == "" {
				require.False(t, errors.As(err, &app) && app.NonRetryable(), "retryable: %v", err)
				return
			}
			require.ErrorAs(t, err, &app)
			require.True(t, app.NonRetryable())
			require.Equal(t, tt.kind, app.Type())
		})
	}
}
