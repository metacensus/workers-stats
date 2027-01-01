//go:build integration

package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/metacensus/library-agents/e2e/harness"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	"github.com/metacensus/library-api/go/kit"
	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
	"github.com/metacensus/workers-stats/internal/project"
	"github.com/metacensus/workers-stats/internal/stager"
)

// The checks the Agent runs once Prepare has: both work trees' HEAD, each
// the top of its own repository, the sha256 of every PDF and PNG under
// data/, and whether any data/processed/ is left.
var (
	heads     = "cd /workspace && " + head(project.Tree) + " && " + head(project.Submodule)
	sums      = "cd /workspace && test ! -e .corpus && find " + project.Tree + " -name .git -prune -o -type f -path '*/data/*' \\( -name '*.pdf' -o -name '*.png' \\) -print | LC_ALL=C sort | xargs sha256sum"
	processed = "cd /workspace && ls -d " + project.Tree + "/data/processed " + project.Submodule + "/data/processed 2>/dev/null; echo checked"
)

func TestPrepareProject_ChecksTheCorpusOut(t *testing.T) {
	tests := []struct {
		name  string
		phase uint32
		// stager is whether the corpus is what the stager staged from the
		// project's repositories, and not the fixture's bundles.
		stager bool
		// processed is what the processed check prints.
		processed string
	}{
		{name: "phase1", phase: 1, processed: project.Tree + "/data/processed\nchecked\n"},
		{name: "phase0", phase: 0, processed: "checked\n"},
		{name: "staged-phase1", phase: 1, stager: true, processed: project.Tree + "/data/processed\nchecked\n"},
		{name: "staged-phase0", phase: 0, stager: true, processed: "checked\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s := harness.New(t)
			corpus := stage(t, s, tt.phase, tt.stager)

			run := s.Operant(analysis.PrepareProjectName, corpus, harness.Sh(heads), harness.Sh(sums), harness.Sh(processed), harness.Done())
			outputs := run.ToolOutputs()

			if len(outputs) != 3 {
				t.Fatalf("the step answered %d calls, want 3: %v", len(outputs), outputs)
			}
			for i, out := range outputs {
				if _, status := harness.Cut(out); out.GetError() || !strings.HasPrefix(status, "[exited 0 ") {
					t.Fatalf("check %d answered %v, want it exited 0", i, out)
				}
			}
			if printed, _ := harness.Cut(outputs[0]); strings.Count(printed, "\n") != 2 {
				t.Errorf("the work trees' HEADs printed %q, want a commit for each", printed)
			}
			if printed, _ := harness.Cut(outputs[1]); printed != wantSums(tt.phase) {
				t.Errorf("the PDFs and PNGs under data/ summed\n%s\nwant their LFS content's\n%s", printed, wantSums(tt.phase))
			}
			if printed, _ := harness.Cut(outputs[2]); printed != tt.processed {
				t.Errorf("data/processed/ checked %q, want %q", printed, tt.processed)
			}
		})
	}
}

// head prints dir's HEAD, and fails unless dir is the top of its own
// repository, not a directory of another's.
func head(dir string) string {
	return "git -C " + dir + " rev-parse --verify --quiet HEAD && test \"$(git -C " + dir + " rev-parse --show-toplevel)\" = /workspace/" + dir
}

// stage puts the invented project in the store under keys of the test's own,
// its fixture files, or, when staged, its repositories as the stager stages
// them, sets pods from the store, and is them as a corpus of phase.
func stage(t *testing.T, s *harness.Scenario, phase uint32, staged bool) *statsv1.ProjectCorpus {
	t.Helper()
	store := s.ObjectStore()
	creds := credentials(store.AccessKeyID, store.SecretAccessKey)
	pods.Store(&grant.S3{Bucket: store.PodEndpoint + "/" + bucket, Region: "us-east-1", Credentials: creds})
	here := &grant.S3{Bucket: store.Endpoint + "/" + bucket, Region: "us-east-1", Credentials: creds}
	prefix := "corpus/" + strings.ReplaceAll(t.Name(), "/", "-")
	if staged {
		demo, _ := project.Repos(t)
		st := &stager.Stager{Name: project.Tree, URL: demo, Phase: phase, Prefix: prefix, Grants: here, LFSEndpoint: project.NewLFSServer(t, "").Endpoint, Insecure: true}
		corpus, err := st.Stage(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return corpus
	}
	key := func(path string) string { return prefix + "/" + path }
	files := project.Files(t)
	for path, data := range files {
		put(t, here, key(path), data)
	}
	return project.Corpus(files, phase, key)
}

// wantSums is what sha256sum prints of the LFS files phase holds, by path.
func wantSums(phase uint32) string {
	var want strings.Builder
	for _, path := range slices.Sorted(maps.Keys(project.LFS)) {
		if phase == 0 && strings.Contains(path, "/data/processed/") {
			continue
		}
		sum := sha256.Sum256(project.LFS[path])
		fmt.Fprintf(&want, "%s  %s\n", hex.EncodeToString(sum[:]), path)
	}
	return want.String()
}

var client = kit.NewClient(time.Minute)

func put(t *testing.T, g *grant.S3, key string, data []byte) {
	t.Helper()
	r, err := g.Grant(t.Context(), &sandboxv1.GrantInput{Key: key, Access: sandboxv1.GrantAccess_GRANT_ACCESS_WRITE})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, r.GetUrl(), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("put %s: the store answered %s", key, resp.Status)
	}
}
