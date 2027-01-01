package analysis

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	agentv1 "github.com/metacensus/library-agents/gen/agent/v1"
	execdv1 "github.com/metacensus/library-agents/gen/execd/v1"
	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	agent "github.com/metacensus/library-agents/lib/agent/v1"
	operant "github.com/metacensus/library-agents/lib/operant/v1"
	"github.com/metacensus/library-agents/lib/sandbox/v1/handle"
	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
)

// projectCorpusChange gates PrepareCorpus: fetching a project's corpus in
// parallel and checking its work trees out from it.
const projectCorpusChange = "project-corpus"

const (
	// bundleSuffix marks a repository's git bundle among a corpus's files.
	bundleSuffix = ".bundle"
	// corpusDir is where the corpus is fetched to, under /workspace, before
	// the work trees are checked out of it; checkout removes it.
	corpusDir = ".corpus"
	// processedDir is the corpus a phase 0 sandbox holds none of, in each work tree.
	processedDir = "data/processed"
	// noLFS has git check pointers out as they are, whatever LFS filter its
	// config names: checkout places each LFS file itself.
	noLFS = "-c filter.lfs.process= -c filter.lfs.smudge= -c filter.lfs.required=false"
	// checkoutTimeout bounds cloning the bundles and placing the LFS files.
	checkoutTimeout = 10 * time.Minute
)

// BadCorpusType is the type of the error a corpus PrepareCorpus refuses
// fails with, before any command.
const BadCorpusType = "BadCorpus"

// corpusSegment is one segment of a corpus path, which the checkout's
// command holds quoted.
var corpusSegment = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*$`)

// PrepareCorpus fills a new sandbox's /workspace with corpus: it fetches
// every object the phase holds, all at once, through the store, then clones
// each bundle into its work tree, the outer first, and places each LFS file
// over its pointer. A phase 0 sandbox holds no data/processed/ in any work
// tree. Only each object's URL, path, digest and size reach history.
func PrepareCorpus(ctx workflow.Context, corpus *statsv1.ProjectCorpus, sandbox *sandboxv1.Handle) error {
	if workflow.GetVersion(ctx, projectCorpusChange, workflow.DefaultVersion, 1) == workflow.DefaultVersion {
		return nil
	}
	files, err := phased(corpus)
	if err != nil {
		return temporal.NewNonRetryableApplicationError(err.Error(), BadCorpusType, nil)
	}
	staged := make([]Staged, len(files))
	for i, f := range files {
		staged[i] = Staged{Path: corpusDir + "/" + f.GetPath(), Key: f.GetKey(), Sha256: f.GetSha256(), Size: f.GetSize()}
	}
	if err := fetchAll(ctx, sandbox, staged); err != nil {
		return err
	}
	exit, err := handle.Run(ctx, sandbox, checkout(files, corpus.GetPhase()), checkoutTimeout)
	if err != nil {
		return err
	}
	if exit.State.GetStatus() != execdv1.Status_STATUS_EXITED || exit.State.GetExit() != 0 {
		return fmt.Errorf("the corpus's checkout ended %v: %s", exit.State, tail(exit.Output))
	}
	return nil
}

// phased is the files of corpus that its phase holds, each path checked,
// and at least one bundle among them. Phase 0 holds none under
// data/processed/.
func phased(corpus *statsv1.ProjectCorpus) ([]*statsv1.StagedFile, error) {
	var files []*statsv1.StagedFile
	bundles := 0
	for _, f := range corpus.GetFiles() {
		if err := corpusPath(f.GetPath()); err != nil {
			return nil, err
		}
		if strings.HasSuffix(f.GetPath(), bundleSuffix) {
			bundles++
		} else if corpus.GetPhase() == 0 && processed(f.GetPath()) {
			continue
		}
		files = append(files, f)
	}
	if bundles == 0 {
		return nil, errors.New("the corpus holds no repository's bundle")
	}
	return files, nil
}

// corpusPath refuses a path that is not relative to /workspace in plain
// segments, none of them hidden or read as an option.
func corpusPath(p string) error {
	for _, segment := range strings.Split(p, "/") {
		if !corpusSegment.MatchString(segment) {
			return fmt.Errorf("the corpus path %q is not relative segments of letters, digits, '.', '_' and '-', none starting with '.' or '-'", p)
		}
	}
	return nil
}

// processed is whether path is under a work tree's data/processed/.
func processed(p string) bool {
	return strings.HasPrefix(p, processedDir+"/") || strings.Contains(p, "/"+processedDir+"/")
}

// fetchAll has the sandbox fetch every staged file at once, each as fetch
// fetches one. One failure is returned as it is, so its type and whether it
// retries survive; several are joined.
func fetchAll(ctx workflow.Context, sandbox *sandboxv1.Handle, staged []Staged) error {
	errs := make([]error, len(staged))
	wg := workflow.NewWaitGroup(ctx)
	for i, f := range staged {
		wg.Add(1)
		workflow.Go(ctx, func(ctx workflow.Context) {
			defer wg.Done()
			errs[i] = fetchRegranted(ctx, sandbox, f)
		})
	}
	wg.Wait(ctx)
	errs = slices.DeleteFunc(errs, func(err error) bool { return err == nil })
	if len(errs) == 1 {
		return errs[0]
	}
	return errors.Join(errs...)
}

// checkout is the command that checks files out in /workspace from
// corpusDir: each bundle cloned into its work tree, the outer first, each
// LFS file moved over its pointer, and, in phase 0, each work tree's
// data/processed/ removed.
func checkout(files []*statsv1.StagedFile, phase uint32) string {
	var trees, lfs []string
	for _, f := range files {
		if tree, ok := strings.CutSuffix(f.GetPath(), bundleSuffix); ok {
			trees = append(trees, tree)
		} else {
			lfs = append(lfs, f.GetPath())
		}
	}
	slices.SortStableFunc(trees, func(a, b string) int {
		return strings.Count(a, "/") - strings.Count(b, "/")
	})
	lines := []string{"set -e", "cd /workspace"}
	for _, tree := range trees {
		lines = append(lines, fmt.Sprintf("git %s clone --quiet '%s/%s%s' '%s'", noLFS, corpusDir, tree, bundleSuffix, tree))
	}
	for _, p := range lfs {
		lines = append(lines, fmt.Sprintf("test -f '%s' || { echo 'no pointer at %s' >&2; exit 1; }", p, p))
		lines = append(lines, fmt.Sprintf("mv -f '%s/%s' '%s'", corpusDir, p, p))
	}
	if phase == 0 {
		for _, tree := range trees {
			lines = append(lines, fmt.Sprintf("rm -rf '%s'", path.Join(tree, processedDir)))
		}
	}
	return strings.Join(append(lines, "rm -rf "+corpusDir), "\n")
}

// PrepareProjectName is the harness's Operant over a project's corpus.
const PrepareProjectName = "PrepareProject"

// PrepareProject is an Operant whose Prepare is PrepareCorpus, in a
// stats-python sandbox, its Agent the harness's scripted model. No worker
// registers it: the replay test and make test-integration do, until a
// workflow that names a project takes PrepareCorpus up.
func PrepareProject() operant.Operant[*statsv1.ProjectCorpus, *agentv1.Instructions] {
	return operant.Operant[*statsv1.ProjectCorpus, *agentv1.Instructions]{
		Name: PrepareProjectName,
		Agent: agent.Def{
			Provider: "scripted",
			Model:    "claude-test",
			Sandbox:  PythonSandbox,
			Tools:    []agent.Toolset{agent.Command},
			Prompt: agent.Prompt{
				Fixed:   "Read the research project under /workspace.",
				Charter: "The project is at phase {{.Phase}}.",
			},
		},
		Prepare: PrepareCorpus,
	}
}

// CheckCorpusPath is whether p is a path PrepareCorpus accepts in a corpus.
func CheckCorpusPath(p string) error { return corpusPath(p) }
