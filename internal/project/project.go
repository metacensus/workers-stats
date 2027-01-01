// Package project is an invented research project as a corpus stages it,
// for the tests that prepare a sandbox from one: the project, demo, and its
// submodule, at demo/lib/shared, each a git bundle, and their LFS files,
// committed as pointers.
package project

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
)

// LFS is each LFS file's content, by its path under /workspace.
var LFS = map[string][]byte{
	"demo/data/raw/trial.pdf":               []byte("%PDF-1.4\n% An invented trial report.\n%%EOF\n"),
	"demo/data/processed/forest.png":        append([]byte("\x89PNG\r\n\x1a\n"), "an invented forest plot"...),
	"demo/lib/shared/data/raw/codebook.pdf": []byte("%PDF-1.4\n% An invented codebook.\n%%EOF\n"),
}

// The work trees' paths under /workspace.
const (
	Tree      = "demo"
	Submodule = "demo/lib/shared"
)

// Repos builds the two repositories and is their paths, the project's and
// its submodule's, the project's .gitmodules naming the submodule by its
// path.
func Repos(t *testing.T) (demo, shared string) {
	t.Helper()
	dir := t.TempDir()
	shared, demo = filepath.Join(dir, "shared"), filepath.Join(dir, "demo")
	repo(t, shared, "codebook.pdf", "data/raw/codebook.pdf")
	repo(t, demo, "trial.pdf", "data/raw/trial.pdf", "data/processed/forest.png")
	git(t, demo, "-c", "protocol.file.allow=always", "submodule", "add", "--quiet", shared, "lib/shared")
	git(t, demo, "commit", "--quiet", "-m", "The project holds the shared codebook.")
	return demo, shared
}

// Commit adds a commit to the repository at dir, past the one a gitlink may
// record.
func Commit(t *testing.T, dir, message string) {
	t.Helper()
	write(t, filepath.Join(dir, "NOTES.md"), []byte(message+"\n"))
	git(t, dir, "add", "NOTES.md")
	git(t, dir, "commit", "--quiet", "-m", message)
}

// Files is the corpus's files by path: a bundle of each repository, and
// each LFS file.
func Files(t *testing.T) map[string][]byte {
	t.Helper()
	demo, shared := Repos(t)
	dir := t.TempDir()

	files := maps.Clone(LFS)
	for path, repo := range map[string]string{Tree + ".bundle": demo, Submodule + ".bundle": shared} {
		out := filepath.Join(dir, filepath.Base(repo)+".bundle")
		git(t, repo, "bundle", "create", "--quiet", out, "--all")
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		files[path] = data
	}
	return files
}

// Corpus is files, staged each under the key key names, as a corpus of phase.
func Corpus(files map[string][]byte, phase uint32, key func(path string) string) *statsv1.ProjectCorpus {
	corpus := &statsv1.ProjectCorpus{Phase: phase}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		sum := sha256.Sum256(files[path])
		corpus.Files = append(corpus.Files, &statsv1.StagedFile{Path: path, Key: key(path), Sha256: hex.EncodeToString(sum[:]), Size: uint64(len(files[path]))})
	}
	return corpus
}

// repo commits a README, LFS's attributes and the pointer of each of lfs,
// a path in the repository whose content LFS holds under the tree's path.
func repo(t *testing.T, dir, readme string, lfs ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "--quiet", "-b", "main")
	write(t, filepath.Join(dir, "README.md"), []byte("An invented project; "+readme+" is its own.\n"))
	write(t, filepath.Join(dir, ".gitattributes"), []byte("*.pdf filter=lfs diff=lfs merge=lfs -text\n*.png filter=lfs diff=lfs merge=lfs -text\n"))
	tree := Tree
	if filepath.Base(dir) == "shared" {
		tree = Submodule
	}
	for _, path := range lfs {
		write(t, filepath.Join(dir, path), Pointer(LFS[tree+"/"+path]))
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "--quiet", "-m", "The project begins.")
}

// Pointer is the LFS pointer git holds in data's place.
func Pointer(data []byte) []byte {
	sum := sha256.Sum256(data)
	return fmt.Appendf(nil, "version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", hex.EncodeToString(sum[:]), len(data))
}

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// git runs git in dir as an invented author at a fixed time, so the bundles
// are the same bytes on every run.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "user.name=Invented", "-c", "user.email=invented@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2026-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-01-01T00:00:00Z", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func baseName(p string) string { return filepath.Base(p) }
