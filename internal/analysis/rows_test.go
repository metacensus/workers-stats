package analysis

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	mcv1 "github.com/metacensus/library-api/go/metacensus/v1"
	"github.com/metacensus/workers-stats/internal/api"
)

func number(s string) *mcv1.Value { return &mcv1.Value{Kind: mcv1.Value_Number, Number: s} }

func quantity(printed, value string) *mcv1.Value {
	return &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{AsPrinted: printed, Scale: "count", Value: value}}
}

func armRow(key string, events, total *mcv1.Value) *mcv1.ResultRow {
	return &mcv1.ResultRow{Entity: "arm", Key: key, Cells: []*mcv1.ResultCell{
		{Field: "n_events", Values: []*mcv1.Value{events}, EvidenceKeys: []string{"q1"}},
		{Field: "n_total", Values: []*mcv1.Value{total}, EvidenceKeys: []string{"t1"}},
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

// countsResults is the run's results, by paper; paper-z is no study's.
func countsResults() map[string][]*mcv1.Result {
	return map[string][]*mcv1.Result{
		"paper-a": {{Id: "result:a", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			armRow("a-exp", number("3"), quantity(" 1,000", "1000")),
			armRow("a-cmp", number("7"), quantity("98", "98")),
		}}},
		"paper-b": {{Id: "result:b", PaperId: "paper-b", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
			{Entity: "study", Key: "b-study"},
			armRow("b-exp", number("0"), number("40")),
			armRow("b-cmp", quantity("2", "2"), number("41")),
		}}},
		"paper-z": {{Id: "result:z", PaperId: "paper-z", SchemaVersion: "v2"}},
	}
}

func TestResultRows_Rows(t *testing.T) {
	want := []Row{
		{RowID: "a-exp", PaperID: "paper-a", TreatmentEvents: 3, TreatmentTotal: 1000, ControlEvents: 7, ControlTotal: 98},
		{RowID: "b-exp", PaperID: "paper-b", TreatmentEvents: 0, TreatmentTotal: 40, ControlEvents: 2, ControlTotal: 41},
	}
	aExp := func(r map[string][]*mcv1.Result) *mcv1.ResultRow { return r["paper-a"][0].Rows[0] }
	tests := []struct {
		name    string
		spec    func(*mcv1.AnalysisSpec)
		results func(map[string][]*mcv1.Result)
		// status, when set, is every call's answer.
		status int
		want   []Row
		kind   string // a non-retryable error's type
		error  string
		// hidden is a value the error must not carry.
		hidden string
	}{
		{
			name:  "error - a selection without counts",
			spec:  func(s *mcv1.AnalysisSpec) { s.Selection.Counts = nil },
			kind:  "RowsNotCounts",
			error: "stats-run pools from counts; the selection sets none",
		},
		{name: "success - each study's arm rows' counts, as numbers and quantities", want: want},
		{
			name: "success - a result at another schema version is not read",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a1", PaperId: "paper-a", SchemaVersion: "v1", Rows: []*mcv1.ResultRow{
					armRow("a-exp", number("5"), number("5")),
				}})
			},
			want: want,
		},
		{
			name:    "success - a derived count, where the selection keeps derived values",
			spec:    func(s *mcv1.AnalysisSpec) { s.Selection.IncludeDerived = true },
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[1].EvidenceKeys = nil },
			want:    want,
		},
		{
			name:    "success - an excluded paper's study gives no row, its faulty value unread",
			spec:    exclude("paper-a"),
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			want:    want[1:],
		},
		{
			name:    "success - an overlap's dropped paper's study gives no row, its faulty value unread",
			spec:    overlap("paper-b", "paper-a"),
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			want:    want[1:],
		},
		{
			name:    "error - an arm row not in the results",
			results: func(r map[string][]*mcv1.Result) { r["paper-b"][0].Rows = r["paper-b"][0].Rows[:2] },
			kind:    "RowsNotStudies",
			error:   "comparator arm row b-cmp of paper-b: 0 rows at schema v2, not one",
		},
		{
			name: "error - two rows for one key",
			results: func(r map[string][]*mcv1.Result) {
				r["paper-a"] = append(r["paper-a"], &mcv1.Result{Id: "result:a2", PaperId: "paper-a", SchemaVersion: "v2", Rows: []*mcv1.ResultRow{
					armRow("a-exp", number("3"), number("100")),
				}})
			},
			kind:  "RowsNotStudies",
			error: "exposed arm row a-exp of paper-a: 2 rows at schema v2, not one",
		},
		{
			name:    "error - a missing cell",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells = aExp(r).Cells[:1] },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_total is not one non-negative integer",
		},
		{
			name:    "error - a derived count, where the selection keeps reported values",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[1].EvidenceKeys = nil },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_total is derived, and the selection keeps reported values only",
		},
		{
			name:    "error - a decimal count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2.5") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer",
			hidden:  "2.5",
		},
		{
			name:    "error - a negative count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("-4") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer",
			hidden:  "-4",
		},
		{
			name: "error - a printed range",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[1].Values[0] = &mcv1.Value{Kind: mcv1.Value_Quantity, Quantity: &mcv1.ValueQuantity{
					AsPrinted: "90-110", Scale: "count", Lower: &mcv1.ValueBound{Value: "90"}, Upper: &mcv1.ValueBound{Value: "110"},
				}}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_total is not one non-negative integer",
		},
		{
			name:    "error - a bound printed as a count",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = quantity("<5", "5") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: field n_events is not one non-negative integer",
			hidden:  "<5",
		},
		{
			name: "error - a percent",
			results: func(r map[string][]*mcv1.Result) {
				v := quantity("5%", "5")
				v.Quantity.Scale = "percent"
				aExp(r).Cells[0].Values[0] = v
			},
			kind:   "RowsNotStudies",
			error:  "row a-exp of paper-a: field n_events is not one non-negative integer",
			hidden: "5%",
		},
		{
			name: "error - a quantity without a scale",
			results: func(r map[string][]*mcv1.Result) {
				v := quantity("3", "3")
				v.Quantity.Scale = ""
				aExp(r).Cells[0].Values[0] = v
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer",
		},
		{
			name: "error - two values in a cell",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values = append(aExp(r).Cells[0].Values, number("4"))
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer",
		},
		{
			name: "error - a count as text",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values[0] = &mcv1.Value{Kind: mcv1.Value_Text, Text: "3"}
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: field n_events is not one non-negative integer",
		},
		{
			name:    "error - more events than the total",
			results: func(r map[string][]*mcv1.Result) { aExp(r).Cells[0].Values[0] = number("2000") },
			kind:    "RowsNotStudies",
			error:   "row a-exp of paper-a: n_total is not positive and at least n_events",
			hidden:  "2000",
		},
		{
			name: "error - a total of none",
			results: func(r map[string][]*mcv1.Result) {
				aExp(r).Cells[0].Values[0], aExp(r).Cells[1].Values[0] = number("0"), number("0")
			},
			kind:  "RowsNotStudies",
			error: "row a-exp of paper-a: n_total is not positive and at least n_events",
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
	const results = "/metacensus/api/v1/topic/topic:t/run/run:1/result"
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := countsSpec()
			if tt.spec != nil {
				tt.spec(spec)
			}
			served := countsResults()
			if tt.results != nil {
				tt.results(served)
			}
			var lists int
			var gets []string
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tt.status != 0 {
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(`{"error": "no", "code": "not_admitted"}`))
					return
				}
				var answer proto.Message
				if r.Method == http.MethodGet && r.URL.Path == results && r.URL.RawQuery == "" {
					lists++
					list := &mcv1.ResultList{}
					for _, paper := range served {
						for _, res := range paper {
							list.Items = append(list.Items, &mcv1.ResultSummary{Id: res.GetId(), PaperId: res.GetPaperId(), SchemaVersion: res.GetSchemaVersion(), Rows: uint32(len(res.GetRows()))})
						}
					}
					answer = list
				} else if id, ok := strings.CutPrefix(r.URL.Path, results+"/"); ok && r.Method == http.MethodGet {
					gets = append(gets, id)
					for _, paper := range served {
						for _, res := range paper {
							if res.GetId() == id {
								answer = res
							}
						}
					}
				}
				if answer == nil {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				data, err := protojson.Marshal(answer)
				if err != nil {
					t.Errorf("marshal %s: %v", r.URL, err)
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write(data)
			}))
			defer s.Close()
			token := filepath.Join(t.TempDir(), "token")
			require.NoError(t, os.WriteFile(token, []byte("t"), 0o600))
			act := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			act.RegisterActivityWithOptions(ResultRows{API: &api.Client{BaseURL: s.URL, TokenFile: token, HTTP: s.Client()}}.Rows, activity.RegisterOptions{Name: "rows"})

			val, err := act.ExecuteActivity("rows", spec)

			if tt.error == "" {
				require.NoError(t, err)
				var got []Row
				require.NoError(t, val.Get(&got))
				require.Equal(t, tt.want, got)
				require.Equal(t, 1, lists)
				var fetched []string
				for _, row := range tt.want {
					fetched = append(fetched, strings.Replace(row.PaperID, "paper-", "result:", 1))
				}
				require.ElementsMatch(t, fetched, gets)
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

func TestReadingRows_HeartbeatOutlastsACall(t *testing.T) {
	t.Setenv("METACENSUS_API_URL", "http://api")
	t.Setenv("METACENSUS_API_TOKEN_FILE", "token")
	client, err := clientFromEnv()
	require.NoError(t, err)
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()

	var heartbeat time.Duration
	env.ExecuteWorkflow(func(ctx workflow.Context) error {
		heartbeat = workflow.GetActivityOptions(readingRows(ctx)).HeartbeatTimeout
		return nil
	})

	require.NoError(t, env.GetWorkflowError())
	require.Greater(t, heartbeat, client.HTTP.Timeout)
}
