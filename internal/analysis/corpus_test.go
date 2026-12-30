package analysis

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"

	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	sandboxmocks "github.com/metacensus/library-agents/mocks/sandbox/v1"
	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
)

// corpusFile is a staged file at path, its key and digest invented.
func corpusFile(path string) *statsv1.StagedFile {
	return &statsv1.StagedFile{Path: path, Key: "corpus/" + path, Sha256: strings.Repeat("a", 64), Size: 3}
}

// inventedCorpus is a project, demo, and its submodule at demo/lib/shared,
// the submodule listed first, with an LFS file in each and one under the
// project's data/processed/.
func inventedCorpus(phase uint32) *statsv1.ProjectCorpus {
	return &statsv1.ProjectCorpus{Phase: phase, Files: []*statsv1.StagedFile{
		corpusFile("demo/lib/shared.bundle"),
		corpusFile("demo.bundle"),
		corpusFile("demo/data/raw/trial.pdf"),
		corpusFile("demo/data/processed/forest.png"),
		corpusFile("demo/lib/shared/data/raw/codebook.pdf"),
	}}
}

func paths(files []*statsv1.StagedFile) []string {
	var out []string
	for _, f := range files {
		out = append(out, f.GetPath())
	}
	return out
}

func TestPhased(t *testing.T) {
	tests := []struct {
		name   string
		corpus *statsv1.ProjectCorpus
		want   []string
		error  string
	}{
		{
			name:   "error - a corpus with no bundle is refused",
			corpus: &statsv1.ProjectCorpus{Phase: 1, Files: []*statsv1.StagedFile{corpusFile("demo/data/raw/trial.pdf")}},
			error:  "no repository's bundle",
		},
		{name: "error - a path climbing out is refused", corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{corpusFile("demo/../x.bundle")}}, error: "not relative segments"},
		{name: "error - an absolute path is refused", corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{corpusFile("/demo.bundle")}}, error: "not relative segments"},
		{name: "error - a hidden segment is refused", corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{corpusFile("demo/.git/x.bundle")}}, error: "not relative segments"},
		{name: "error - a segment read as an option is refused", corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{corpusFile("demo/--depth.bundle")}}, error: "not relative segments"},
		{name: "error - a quote is refused", corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{corpusFile("demo'; rm -rf x.bundle")}}, error: "not relative segments"},
		{
			name:   "success - phase 1 holds every file",
			corpus: inventedCorpus(1),
			want:   []string{"demo/lib/shared.bundle", "demo.bundle", "demo/data/raw/trial.pdf", "demo/data/processed/forest.png", "demo/lib/shared/data/raw/codebook.pdf"},
		},
		{
			name:   "success - phase 0 holds nothing under data/processed/",
			corpus: inventedCorpus(0),
			want:   []string{"demo/lib/shared.bundle", "demo.bundle", "demo/data/raw/trial.pdf", "demo/lib/shared/data/raw/codebook.pdf"},
		},
		{
			name: "success - phase 0 holds nothing under a work tree's data/processed/ at the root",
			corpus: &statsv1.ProjectCorpus{Files: []*statsv1.StagedFile{
				corpusFile("data.bundle"), corpusFile("data/processed/a.png"), corpusFile("data/processed-notes/b.pdf"),
			}},
			want: []string{"data.bundle", "data/processed-notes/b.pdf"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := phased(tt.corpus)
			if tt.error != "" {
				require.ErrorContains(t, err, tt.error)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, paths(got))
		})
	}
}

func TestCheckout(t *testing.T) {
	tests := []struct {
		name  string
		phase uint32
		want  string
	}{
		{
			name:  "success - phase 1 clones the outer tree first and places each LFS file",
			phase: 1,
			want: `set -e
cd /workspace
git -c filter.lfs.process= -c filter.lfs.smudge= -c filter.lfs.required=false clone --quiet '.corpus/demo.bundle' 'demo'
git -c filter.lfs.process= -c filter.lfs.smudge= -c filter.lfs.required=false clone --quiet '.corpus/demo/lib/shared.bundle' 'demo/lib/shared'
test -f 'demo/data/raw/trial.pdf' || { echo 'no pointer at demo/data/raw/trial.pdf' >&2; exit 1; }
mv -f '.corpus/demo/data/raw/trial.pdf' 'demo/data/raw/trial.pdf'
test -f 'demo/data/processed/forest.png' || { echo 'no pointer at demo/data/processed/forest.png' >&2; exit 1; }
mv -f '.corpus/demo/data/processed/forest.png' 'demo/data/processed/forest.png'
test -f 'demo/lib/shared/data/raw/codebook.pdf' || { echo 'no pointer at demo/lib/shared/data/raw/codebook.pdf' >&2; exit 1; }
mv -f '.corpus/demo/lib/shared/data/raw/codebook.pdf' 'demo/lib/shared/data/raw/codebook.pdf'
rm -rf .corpus`,
		},
		{
			name: "success - phase 0 removes each work tree's data/processed/",
			want: `set -e
cd /workspace
git -c filter.lfs.process= -c filter.lfs.smudge= -c filter.lfs.required=false clone --quiet '.corpus/demo.bundle' 'demo'
git -c filter.lfs.process= -c filter.lfs.smudge= -c filter.lfs.required=false clone --quiet '.corpus/demo/lib/shared.bundle' 'demo/lib/shared'
test -f 'demo/data/raw/trial.pdf' || { echo 'no pointer at demo/data/raw/trial.pdf' >&2; exit 1; }
mv -f '.corpus/demo/data/raw/trial.pdf' 'demo/data/raw/trial.pdf'
test -f 'demo/lib/shared/data/raw/codebook.pdf' || { echo 'no pointer at demo/lib/shared/data/raw/codebook.pdf' >&2; exit 1; }
mv -f '.corpus/demo/lib/shared/data/raw/codebook.pdf' 'demo/lib/shared/data/raw/codebook.pdf'
rm -rf 'demo/data/processed'
rm -rf 'demo/lib/shared/data/processed'
rm -rf .corpus`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, err := phased(inventedCorpus(tt.phase))
			require.NoError(t, err)
			require.Equal(t, tt.want, checkout(files, tt.phase))
		})
	}
}

// corpusSandbox is the sandbox's Fetch and the worker's Grant over a
// corpus: each fetch waits until every file it expects has begun to fetch,
// so a Prepare that fetches one file at a time fails.
type corpusSandbox struct {
	mu       sync.Mutex
	expected int
	begun    map[string]bool
	all      chan struct{}
	grants   int
	fetched  []string
	refusals map[string]error
}

func newCorpusSandbox(env *testsuite.TestWorkflowEnvironment, expected int, refusals map[string]error) *corpusSandbox {
	s := &corpusSandbox{expected: expected, begun: map[string]bool{}, all: make(chan struct{}), refusals: refusals}
	register(env, sandboxv1.GrantActivityName, func(_ context.Context, in *sandboxv1.GrantInput) (*sandboxv1.GrantResult, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.grants++
		return &sandboxv1.GrantResult{Url: stagingURL + in.GetKey()}, nil
	})
	register(env, sandboxv1.FetchActivityName, s.fetch)
	return s
}

func (s *corpusSandbox) fetch(_ context.Context, in *sandboxv1.FetchInput) (*sandboxv1.FetchResult, error) {
	path := strings.TrimPrefix(in.GetPath(), "/workspace/")
	s.mu.Lock()
	if !s.begun[path] {
		s.begun[path] = true
		if len(s.begun) == s.expected {
			close(s.all)
		}
	}
	refusal := s.refusals[path]
	delete(s.refusals, path)
	s.mu.Unlock()
	if refusal != nil {
		return nil, refusal
	}
	select {
	case <-s.all:
	case <-time.After(5 * time.Second):
		return nil, temporal.NewNonRetryableApplicationError(path+" fetched while the others waited", "Sequential", nil)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetched = append(s.fetched, path)
	return &sandboxv1.FetchResult{Path: in.GetPath()}, nil
}

func TestPrepareCorpus(t *testing.T) {
	expired := temporal.NewNonRetryableApplicationError("the store answered 403 Forbidden; grant a new URL", execdv1.Code_CODE_FAILED_PRECONDITION.String(), nil)
	broken := temporal.NewNonRetryableApplicationError("/workspace/.corpus/demo.bundle cannot be written", "CODE_INTERNAL", nil)
	others := []string{".corpus/demo/lib/shared.bundle", ".corpus/demo/data/raw/trial.pdf", ".corpus/demo/data/processed/forest.png", ".corpus/demo/lib/shared/data/raw/codebook.pdf"}
	all := []string{".corpus/demo/lib/shared.bundle", ".corpus/demo.bundle", ".corpus/demo/data/raw/trial.pdf", ".corpus/demo/data/processed/forest.png", ".corpus/demo/lib/shared/data/raw/codebook.pdf"}
	phase0 := []string{".corpus/demo/lib/shared.bundle", ".corpus/demo.bundle", ".corpus/demo/data/raw/trial.pdf", ".corpus/demo/lib/shared/data/raw/codebook.pdf"}
	tests := []struct {
		name     string
		corpus   *statsv1.ProjectCorpus
		before   bool // replaying a run from before projectCorpusChange
		refusals map[string]error
		// begun is the files that begin to fetch, when more than fetched.
		begun   int
		exit    int32
		fetched []string
		grants  int
		error   string
		errType string
	}{
		{name: "error - a corpus with no bundle is refused before any command", corpus: &statsv1.ProjectCorpus{Phase: 1}, errType: BadCorpusType},
		{name: "success - before the change, Prepare runs no command", corpus: inventedCorpus(1), before: true},
		{name: "success - phase 1 fetches every file at once and checks the trees out", corpus: inventedCorpus(1), fetched: all, grants: 5},
		{name: "success - phase 0 fetches nothing under data/processed/", corpus: inventedCorpus(0), fetched: phase0, grants: 4},
		{
			name: "success - a refused URL is granted again", corpus: inventedCorpus(1), fetched: all, grants: 6,
			refusals: map[string]error{".corpus/demo.bundle": expired},
		},
		{
			name: "error - one failed fetch fails as it is, its type kept", corpus: inventedCorpus(1), fetched: others, begun: 5, grants: 5,
			refusals: map[string]error{".corpus/demo.bundle": broken}, errType: "CODE_INTERNAL",
		},
		{name: "error - a checkout that exits 1 fails", corpus: inventedCorpus(1), fetched: all, grants: 5, exit: 1, error: "the corpus's checkout ended"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			if tt.before {
				env.OnGetVersion(projectCorpusChange, workflow.DefaultVersion, 1).Return(workflow.DefaultVersion)
			}
			s := newCorpusSandbox(env, max(tt.begun, len(tt.fetched)), tt.refusals)
			commands := sandboxmocks.NewMockCommandsActivities(t)
			sandboxv1.RegisterCommandsActivities(env, commands)
			if tt.fetched != nil && tt.begun == 0 {
				files, err := phased(tt.corpus)
				require.NoError(t, err)
				want := checkout(files, tt.corpus.GetPhase())
				commands.EXPECT().Run(mock.Anything, mock.MatchedBy(func(in *sandboxv1.RunInput) bool { return in.GetArgs().GetCommand() == want })).
					Return(&sandboxv1.RunResult{State: &execdv1.State{Status: execdv1.Status_STATUS_EXITED, Exit: tt.exit}, Output: "fatal: not a bundle"}, nil).Once()
			}

			env.ExecuteWorkflow(func(ctx workflow.Context) error { return PrepareCorpus(ctx, tt.corpus, sandbox) })
			err := env.GetWorkflowError()

			require.Equal(t, tt.grants, s.grants)
			require.ElementsMatch(t, tt.fetched, s.fetched)
			switch {
			case tt.errType != "":
				var app *temporal.ApplicationError
				require.True(t, errors.As(err, &app), "got %v", err)
				require.Equal(t, tt.errType, app.Type())
				require.True(t, app.NonRetryable(), "%v retries", app)
			case tt.error != "":
				require.ErrorContains(t, err, tt.error)
			default:
				require.NoError(t, err)
			}
		})
	}
}
