package stager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/metacensus/library-agents/lib/sandbox/v1/grant"
	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
	"github.com/metacensus/workers-stats/internal/project"
)

// bucket stands in for an S3-compatible store: it holds what a presigned
// PUT writes, by path, serves it to a presigned GET, and refuses a request
// without a signature.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("X-Amz-Signature") == "" {
		http.Error(w, "unsigned", http.StatusForbidden)
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch r.Method {
	case http.MethodPut:
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		b.objects[r.URL.Path] = data
	case http.MethodGet:
		data, ok := b.objects[r.URL.Path]
		if !ok {
			http.Error(w, "no such key", http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	default:
		http.Error(w, r.Method, http.StatusMethodNotAllowed)
	}
}

func newBucket(t *testing.T) (*grant.S3, *bucket) {
	t.Helper()
	b := &bucket{objects: map[string][]byte{}}
	server := httptest.NewServer(b)
	t.Cleanup(server.Close)
	creds := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		return aws.Credentials{AccessKeyID: "AKIDTEST", SecretAccessKey: "test"}, nil
	})
	return &grant.S3{Bucket: server.URL + "/data", Region: "us-east-1", Credentials: creds}, b
}

// logger is a logger and the buffer holding its output.
func logger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func newStager(t *testing.T, demo string, grants Granter, l *project.LFSServer) *Stager {
	t.Helper()
	return &Stager{Name: project.Tree, URL: demo, Phase: 1, Prefix: "stats/corpus/demo", Grants: grants, LFSEndpoint: l.Endpoint, Insecure: true}
}

// objects is the bucket's keys.
func (b *bucket) keys() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for k := range b.objects {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func TestStage_RoundTrip(t *testing.T) {
	demo, _ := project.Repos(t)
	grants, b := newBucket(t)
	lfs := project.NewLFSServer(t, "")
	log, logged := logger()
	s := newStager(t, demo, grants, lfs)
	s.Log = log

	corpus, err := s.Stage(t.Context())
	require.NoError(t, err)

	// Every object lies under the prefix, in the bucket's path-style layout,
	// and the corpus is the last.
	want := []string{"/data/stats/corpus/demo/corpus.json"}
	var paths []string
	for _, f := range corpus.GetFiles() {
		paths = append(paths, f.GetPath())
		want = append(want, "/data/"+f.GetKey())
		require.True(t, strings.HasPrefix(f.GetKey(), "stats/corpus/demo/"), f.GetKey())
	}
	slices.Sort(want)
	require.Equal(t, want, b.keys())
	require.Equal(t, []string{
		"demo.bundle", "demo/data/processed/forest.png", "demo/data/raw/trial.pdf",
		"demo/lib/shared.bundle", "demo/lib/shared/data/raw/codebook.pdf",
	}, paths)
	require.Equal(t, uint32(1), corpus.GetPhase())

	// Each object is what the corpus records of it, and corpus.json is the
	// corpus.
	dir, bundles := t.TempDir(), t.TempDir()
	for _, f := range corpus.GetFiles() {
		data := b.objects["/data/"+f.GetKey()]
		sum := sha256.Sum256(data)
		require.Equal(t, f.GetSha256(), hex.EncodeToString(sum[:]), f.GetPath())
		require.Equal(t, f.GetSize(), uint64(len(data)), f.GetPath())
	}
	var read statsv1.ProjectCorpus
	require.NoError(t, protojson.Unmarshal(b.objects["/data/stats/corpus/demo/corpus.json"], &read))
	require.Empty(t, cmpCorpus(t, corpus, &read))

	// Fetched as Prepare does, the bundles clone to the project's tree, the
	// outer first, and the LFS files fill its pointers.
	run(t, dir, "clone", "--quiet", b.file(t, bundles, byPath(corpus, project.Tree+".bundle")), project.Tree)
	run(t, dir, "clone", "--quiet", b.file(t, bundles, byPath(corpus, project.Submodule+".bundle")), project.Submodule)
	for _, f := range corpus.GetFiles() {
		if !strings.HasSuffix(f.GetPath(), ".bundle") {
			require.NoError(t, os.WriteFile(filepath.Join(dir, f.GetPath()), b.objects["/data/"+f.GetKey()], 0o644))
		}
	}
	for p, content := range project.LFS {
		got, err := os.ReadFile(filepath.Join(dir, p))
		require.NoError(t, err)
		require.Equal(t, content, got, p)
	}
	require.Equal(t, gitOut(t, demo, "rev-parse", "HEAD"), gitOut(t, filepath.Join(dir, project.Tree), "rev-parse", "HEAD"))
	require.Equal(t, gitlinkOf(t, demo), gitOut(t, filepath.Join(dir, project.Submodule), "rev-parse", "HEAD"))
	require.Contains(t, logged.String(), "demo.bundle")
}

func TestStage_SubmoduleHeadIsTheGitlinksCommit(t *testing.T) {
	demo, shared := project.Repos(t)
	recorded := gitlinkOf(t, demo)
	project.Commit(t, shared, "The shared codebook moves past the project's gitlink.")
	require.NotEqual(t, recorded, gitOut(t, shared, "rev-parse", "HEAD"))
	grants, b := newBucket(t)

	corpus, err := newStager(t, demo, grants, project.NewLFSServer(t, "")).Stage(t.Context())
	require.NoError(t, err)

	dir := t.TempDir()
	tree := filepath.Join(dir, "shared")
	run(t, dir, "clone", "--quiet", b.file(t, dir, byPath(corpus, project.Submodule+".bundle")), tree)
	require.Equal(t, recorded, gitOut(t, tree, "rev-parse", "HEAD"))
}

func TestStage_TheCredentialReachesOnlyTheLFSServerAndNeverALog(t *testing.T) {
	const token = "ghp_inventedTokenValue123"
	demo, _ := project.Repos(t)
	grants, _ := newBucket(t)
	lfs := project.NewLFSServer(t, token)
	log, logged := logger()
	s := newStager(t, demo, grants, lfs)
	s.Token, s.Log, s.Origin = token, log, lfs.URL

	_, err := s.Stage(t.Context())

	require.NoError(t, err)
	require.Equal(t, basicAuth(token), lfs.Auth("batch"))
	require.Empty(t, lfs.Auth("blob"), "the credential stays with the LFS server, not the host its download URL names")
	require.NotContains(t, logged.String(), token)
	require.NotContains(t, logged.String(), strings.TrimPrefix(basicAuth(token), "Basic "))

	// A server that refuses it gives an error that does not hold it.
	refusing := project.NewLFSServer(t, "another")
	s = newStager(t, demo, grants, refusing)
	s.Token, s.Origin = token, refusing.URL
	_, err = s.Stage(t.Context())
	require.ErrorContains(t, err, "401")
	require.NotContains(t, err.Error(), token)
}

func TestStage_AnLFSObjectTheServerLacksFails(t *testing.T) {
	demo, _ := project.Repos(t)
	grants, _ := newBucket(t)
	lfs := project.NewLFSServer(t, "")
	sum := sha256.Sum256(project.LFS["demo/data/raw/trial.pdf"])
	lfs.Missing = hex.EncodeToString(sum[:])

	_, err := newStager(t, demo, grants, lfs).Stage(t.Context())

	require.ErrorContains(t, err, "demo/data/raw/trial.pdf")
	require.ErrorContains(t, err, "object does not exist")
}

func TestStage_RefusesAPrefixOrNameOutsideTheStore(t *testing.T) {
	demo, _ := project.Repos(t)
	grants, b := newBucket(t)
	for name, mutate := range map[string]func(*Stager){
		"dotdot":   func(s *Stager) { s.Prefix = "stats/../other" },
		"empty":    func(s *Stager) { s.Prefix = "" },
		"absolute": func(s *Stager) { s.Prefix = "/stats" },
		"name":     func(s *Stager) { s.Name = "../demo" },
		"origin":   func(s *Stager) { s.Origin = "https://u:tok@example.com" },
		"path":     func(s *Stager) { s.Origin = "https://example.com/x" },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStager(t, demo, grants, project.NewLFSServer(t, ""))
			mutate(s)
			_, err := s.Stage(t.Context())
			require.Error(t, err)
			require.Empty(t, b.keys())
		})
	}
}

func TestPut_RefusesAKeyOutsideThePrefix(t *testing.T) {
	grants, b := newBucket(t)
	s := &Stager{Prefix: "stats/corpus/demo", Grants: grants}
	for _, key := range []string{"stats/corpus/other/x", "x"} {
		require.Error(t, s.put(t.Context(), key, []byte("x")), key)
	}
	require.Empty(t, b.keys())
}

func TestGitConfigEnv(t *testing.T) {
	s := &Stager{Token: "tok", origin: origin("https://example.com/org/demo.git")}
	env := strings.Join(s.gitConfigEnv(), "\n")
	require.Contains(t, env, "GIT_CONFIG_COUNT=1")
	require.Contains(t, env, "http.https://example.com/.extraHeader")
	require.Empty(t, (&Stager{origin: s.origin}).gitConfigEnv())
	require.Empty(t, (&Stager{Token: "tok", origin: origin("/tmp/local/demo")}).gitConfigEnv())
	require.Empty(t, (&Stager{Token: "tok", origin: origin("http://example.com/demo")}).gitConfigEnv())
}

func TestSendsTo(t *testing.T) {
	s := &Stager{Token: "tok", origin: "https://github.com"}
	require.True(t, s.sendsTo("https://github.com/org/demo.git/info/lfs"))
	require.False(t, s.sendsTo("https://attacker.example/x/info/lfs"))
	require.False(t, s.sendsTo("http://github.com/org/demo.git/info/lfs"))
}

func TestEndpoint(t *testing.T) {
	s := &Stager{}
	require.Equal(t, "https://github.com/org/demo.git/info/lfs", s.endpoint("https://github.com/org/demo"))
	require.Equal(t, "https://github.com/org/demo.git/info/lfs", s.endpoint("https://github.com/org/demo.git/"))
}

func TestStage_RefusesASubmoduleThatIsNotHTTPS(t *testing.T) {
	demo, _ := project.Repos(t)
	grants, b := newBucket(t)
	s := newStager(t, demo, grants, project.NewLFSServer(t, ""))
	s.Insecure = false

	_, err := s.Stage(t.Context())

	require.ErrorContains(t, err, "not an https URL")
	require.NotContains(t, b.keys(), "/data/stats/corpus/demo/corpus.json")
}

func TestResolveURL(t *testing.T) {
	require.Equal(t, "https://github.com/org/shared.git", resolveURL("https://github.com/org/demo.git", "git@github.com:org/shared.git"))
	require.Equal(t, "/tmp/x/shared", resolveURL("/tmp/x/demo", "../shared"))
	require.Equal(t, "https://example.com/org/shared.git", resolveURL("https://example.com/org/demo.git", "../shared.git"))
	require.Equal(t, "https://other.example/shared.git", resolveURL("https://example.com/org/demo.git", "https://other.example/shared.git"))
}

func TestParsePointer(t *testing.T) {
	data := project.Pointer([]byte("x"))
	p, ok := parsePointer(data)
	require.True(t, ok)
	require.Equal(t, int64(1), p.size)
	for _, bad := range []string{"", "hello\nworld\nagain", "version https://git-lfs.github.com/spec/v1\noid sha256:xyz\nsize 1\n"} {
		_, ok := parsePointer([]byte(bad))
		require.False(t, ok, bad)
	}
}

func byPath(c *statsv1.ProjectCorpus, p string) *statsv1.StagedFile {
	for _, f := range c.GetFiles() {
		if f.GetPath() == p {
			return f
		}
	}
	return nil
}

// file writes f's object from the bucket into dir and is its path.
func (b *bucket) file(t *testing.T, dir string, f *statsv1.StagedFile) string {
	t.Helper()
	p := filepath.Join(dir, strings.ReplaceAll(f.GetPath(), "/", "_"))
	require.NoError(t, os.WriteFile(p, b.objects["/data/"+f.GetKey()], 0o644))
	return p
}

func cmpCorpus(t *testing.T, a, b *statsv1.ProjectCorpus) string {
	t.Helper()
	x, err := MarshalCorpus(a)
	require.NoError(t, err)
	y, err := MarshalCorpus(b)
	require.NoError(t, err)
	if bytes.Equal(x, y) {
		return ""
	}
	return string(x) + "\n!=\n" + string(y)
}

func gitlinkOf(t *testing.T, repo string) string {
	t.Helper()
	fields := strings.Fields(gitOut(t, repo, "ls-tree", "HEAD", "lib/shared"))
	require.Len(t, fields, 4)
	return fields[2]
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	require.NoError(t, err)
	return strings.TrimSpace(string(out))
}

func run(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-c", "filter.lfs.process=", "-c", "filter.lfs.smudge=", "-c", "filter.lfs.required=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_LFS_SKIP_SMUDGE=1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
}
