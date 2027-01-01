// Package stager stages a research project's repositories in the stats
// store as the stats.v1.ProjectCorpus that the stats agent's Prepare reads:
// each repository, the project and its submodules, one git bundle, and each
// LFS file its own object, each recorded with its sha256 and size.
package stager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"

	sandboxv1 "github.com/metacensus/library-agents/gen/sandbox/v1"
	"github.com/metacensus/library-api/go/kit"
	statsv1 "github.com/metacensus/workers-stats/gen/stats/v1"
	"github.com/metacensus/workers-stats/internal/analysis"
)

// Granter mints the URLs a store is reached by; library-agents' grant.S3 is
// one.
type Granter interface {
	Grant(ctx context.Context, in *sandboxv1.GrantInput) (*sandboxv1.GrantResult, error)
}

// CorpusFile is the object the staged ProjectCorpus is itself written to,
// under the prefix, as protojson.
const CorpusFile = "corpus.json"

// Stager stages one project.
type Stager struct {
	// Name is the project's work tree under /workspace; its submodules are
	// under it, at the paths its tree records.
	Name string
	// URL is the project repository's.
	URL string
	// Phase is the project's phase.
	Phase uint32
	// Prefix is where in the store every object is written, and nowhere else:
	// slash-separated segments as a corpus path's.
	Prefix string
	// Grants mints the write URLs.
	Grants Granter
	// Token is the read credential, sent as basic auth to the origin of each
	// http(s) repository and LFS server, and never written to a log or an
	// error. Empty reads without one.
	Token string
	// LFSEndpoint is the LFS server of a repository: its URL and "/info/lfs"
	// when nil.
	LFSEndpoint func(repoURL string) string
	// Work is the directory the repositories are cloned in; a temporary one,
	// removed after, when empty.
	Work string
	// Log receives one line per object staged; nil logs nothing.
	Log *slog.Logger

	// Origin is the one origin the credential goes to, scheme and host: the
	// project URL's when empty, which is where GitHub serves both its git
	// and its LFS.
	Origin string
	// Insecure reads submodules at local paths and sends the credential
	// over http, for tests against servers and repositories on this machine.
	Insecure bool

	// origin is the project's own, the only one the credential goes to.
	origin string
}

// Stage reads the project and stages it: every repository as a bundle, the
// submodule's with its HEAD at the commit its parent's tree records, and
// every LFS file, then the corpus itself, and is the corpus.
func (s *Stager) Stage(ctx context.Context) (corpus *statsv1.ProjectCorpus, err error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	work := s.Work
	if work == "" {
		if work, err = os.MkdirTemp("", "stager-"); err != nil {
			return nil, err
		}
		defer func() { err = errors.Join(err, os.RemoveAll(work)) }()
	}
	corpus = &statsv1.ProjectCorpus{Phase: s.Phase}
	s.origin = s.Origin
	if s.origin == "" {
		s.origin = origin(s.URL)
	}
	if err := s.repo(ctx, work, corpus, s.Name, s.URL, ""); err != nil {
		return nil, err
	}
	slices.SortFunc(corpus.Files, func(a, b *statsv1.StagedFile) int { return strings.Compare(a.GetPath(), b.GetPath()) })
	data, err := MarshalCorpus(corpus)
	if err != nil {
		return nil, err
	}
	if err := s.put(ctx, s.Prefix+"/"+CorpusFile, data); err != nil {
		return nil, err
	}
	return corpus, nil
}

// check refuses a stager that cannot be told apart from a misuse: a
// credential origin that is not scheme://host, a project name or prefix that
// is not plain corpus segments, which also keeps every
// key under the prefix.
func (s *Stager) check() error {
	if s.URL == "" || s.Grants == nil {
		return errors.New("the stager needs a repository URL and a store")
	}
	if err := analysis.CheckCorpusPath(s.Name); err != nil {
		return fmt.Errorf("the project name: %w", err)
	}
	if s.Origin != "" {
		u, err := url.Parse(s.Origin)
		if err != nil || s.Origin != u.Scheme+"://"+u.Host || u.Host == "" || (u.Scheme != "https" && !(s.Insecure && u.Scheme == "http")) {
			return errors.New("the credential origin is not a lowercase scheme://host over https")
		}
	}
	if err := analysis.CheckCorpusPath(s.Prefix); err != nil {
		return fmt.Errorf("the store prefix: %w", err)
	}
	return nil
}

// repo stages the repository at repoURL as the work tree tree: its bundle,
// its LFS files and, recursively, each submodule its tree records.
func (s *Stager) repo(ctx context.Context, work string, corpus *statsv1.ProjectCorpus, tree, repoURL, commit string) error {
	dir := path.Join(work, strings.ReplaceAll(tree, "/", "_")+".git")
	if _, err := s.clone(ctx, repoURL, dir, commit); err != nil {
		return fmt.Errorf("%s: %w", tree, err)
	}
	bundle, err := s.bundle(ctx, dir)
	if err != nil {
		return fmt.Errorf("%s: %w", tree, err)
	}
	if err := s.stage(ctx, corpus, tree+".bundle", bundle); err != nil {
		return err
	}
	entries, err := s.tree(ctx, dir)
	if err != nil {
		return fmt.Errorf("%s: %w", tree, err)
	}
	var subs map[string]string
	for _, e := range entries {
		switch {
		case e.mode == gitlink:
			if subs == nil {
				if subs, err = s.submoduleURLs(ctx, dir, repoURL); err != nil {
					return fmt.Errorf("%s: %w", tree, err)
				}
			}
			u, ok := subs[e.path]
			if !ok {
				return fmt.Errorf("%s: the tree records a submodule at %s and .gitmodules names none", tree, e.path)
			}
			if origin(u) == "" && !s.Insecure {
				return fmt.Errorf("%s: the submodule at %s is at %q, which is not an https URL", tree, e.path, u)
			}
			if err := s.repo(ctx, work, corpus, tree+"/"+e.path, u, e.sha); err != nil {
				return err
			}
		case e.size > 0 && e.size <= maxPointer:
			data, err := s.blob(ctx, dir, e.sha)
			if err != nil {
				return fmt.Errorf("%s: %w", tree, err)
			}
			p, ok := parsePointer(data)
			if !ok {
				continue
			}
			content, err := s.lfsFetch(ctx, s.endpoint(repoURL), p)
			if err != nil {
				return fmt.Errorf("%s/%s: %w", tree, e.path, err)
			}
			if err := s.stage(ctx, corpus, tree+"/"+e.path, content); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Stager) endpoint(repoURL string) string {
	if s.LFSEndpoint != nil {
		return s.LFSEndpoint(repoURL)
	}
	u := strings.TrimSuffix(repoURL, "/")
	if !strings.HasSuffix(u, ".git") {
		u += ".git"
	}
	return u + "/info/lfs"
}

// stage writes data under the prefix at p, a path the corpus holds, and
// records it.
func (s *Stager) stage(ctx context.Context, corpus *statsv1.ProjectCorpus, p string, data []byte) error {
	if err := analysis.CheckCorpusPath(p); err != nil {
		return err
	}
	sum := sha256.Sum256(data)
	f := &statsv1.StagedFile{Path: p, Key: s.Prefix + "/" + p, Sha256: hex.EncodeToString(sum[:]), Size: uint64(len(data))}
	if err := s.put(ctx, f.GetKey(), data); err != nil {
		return err
	}
	corpus.Files = append(corpus.Files, f)
	if s.Log != nil {
		s.Log.InfoContext(ctx, "staged", "path", f.GetPath(), "key", f.GetKey(), "sha256", f.GetSha256(), "size", f.GetSize())
	}
	return nil
}

var storeClient = kit.NewClient(storeTimeout)

// put writes data at key, which must lie under the prefix, through a write
// URL its grant mints.
func (s *Stager) put(ctx context.Context, key string, data []byte) error {
	if !strings.HasPrefix(key, s.Prefix+"/") {
		return fmt.Errorf("the key %q is not under the prefix %q", key, s.Prefix)
	}
	g, err := s.Grants.Grant(ctx, &sandboxv1.GrantInput{Key: key, Access: sandboxv1.GrantAccess_GRANT_ACCESS_WRITE})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, g.GetUrl(), bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("write %s: the URL the grant minted is not a request", key)
	}
	resp, err := storeClient.Do(req)
	if err != nil {
		// The URL holds a signature: the error names the key alone.
		return fmt.Errorf("write %s failed", key)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("write %s: the store answered %s", key, resp.Status)
	}
	return nil
}

// redact is text without the credential or its basic-auth form.
func (s *Stager) redact(text string) string {
	if s.Token == "" {
		return text
	}
	enc := strings.TrimPrefix(basicAuth(s.Token), "Basic ")
	return strings.NewReplacer(s.Token, "[redacted]", enc, "[redacted]", base64.StdEncoding.EncodeToString([]byte(s.Token)), "[redacted]").Replace(text)
}

func (s *Stager) redactErr(err error) error {
	return errors.New(s.redact(err.Error()))
}
