package stager

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// gitlink is the mode of a tree entry that records a submodule's commit.
const gitlink = "160000"

// maxPointer bounds a blob read as an LFS pointer; a pointer is about 130
// bytes.
const maxPointer = 1024

// git runs git in dir and is its standard output. The credential reaches it
// as config in its environment, never in its arguments, and its stderr is
// returned in the error with the credential removed.
func (s *Stager) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_LFS_SKIP_SMUDGE=1")
	cmd.Env = append(cmd.Env, s.gitConfigEnv()...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, s.redact(strings.TrimSpace(stderr.String())))
	}
	return stdout.Bytes(), nil
}

// gitConfigEnv is the credential as an Authorization header git sends to
// the origin of the project's own repository, and to no other host: a
// submodule's URL is the repository's content, so one on another host is
// read without it.
func (s *Stager) gitConfigEnv() []string {
	if s.Token == "" || s.origin == "" {
		return nil
	}
	header := "Authorization: " + basicAuth(s.Token)
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + s.origin + "/.extraHeader",
		"GIT_CONFIG_VALUE_0=" + header,
	}
}

// origin is the scheme and host of an https repository URL, and empty for
// any other, which the credential is not sent to.
func origin(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// clone makes a bare clone of repoURL in dir, its HEAD at commit when
// commit is not empty, and is the commit HEAD names.
func (s *Stager) clone(ctx context.Context, repoURL, dir, commit string) (string, error) {
	if _, err := s.git(ctx, "", "clone", "--quiet", "--bare", "--", repoURL, dir); err != nil {
		return "", err
	}
	if commit != "" {
		if _, err := s.git(ctx, dir, "rev-parse", "--verify", "--quiet", commit+"^{commit}"); err != nil {
			return "", fmt.Errorf("the repository holds no commit %s, which its parent's gitlink records", commit)
		}
		if _, err := s.git(ctx, dir, "update-ref", "--no-deref", "HEAD", commit); err != nil {
			return "", err
		}
	}
	out, err := s.git(ctx, dir, "rev-parse", "HEAD")
	return strings.TrimSpace(string(out)), err
}

// bundle is the git bundle of every ref of the repository at dir, with HEAD.
func (s *Stager) bundle(ctx context.Context, dir string) ([]byte, error) {
	file := dir + ".bundle"
	if _, err := s.git(ctx, dir, "bundle", "create", "--quiet", file, "--all"); err != nil {
		return nil, err
	}
	return os.ReadFile(file)
}

// entry is one blob or gitlink of HEAD's tree.
type entry struct {
	mode, sha, path string
	size            int
}

// tree is every entry of HEAD's tree, recursively.
func (s *Stager) tree(ctx context.Context, dir string) ([]entry, error) {
	out, err := s.git(ctx, dir, "ls-tree", "-r", "-l", "-z", "HEAD")
	if err != nil {
		return nil, err
	}
	var entries []entry
	for _, rec := range strings.Split(string(out), "\x00") {
		if rec == "" {
			continue
		}
		meta, p, ok := strings.Cut(rec, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			return nil, fmt.Errorf("git ls-tree answered %q", rec)
		}
		e := entry{mode: fields[0], sha: fields[2], path: p}
		if fields[3] != "-" {
			if e.size, err = strconv.Atoi(fields[3]); err != nil {
				return nil, fmt.Errorf("git ls-tree answered %q", rec)
			}
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// blob is the content of the object sha in the repository at dir.
func (s *Stager) blob(ctx context.Context, dir, sha string) ([]byte, error) {
	return s.git(ctx, dir, "cat-file", "blob", sha)
}

// submoduleURLs is the URL of each submodule HEAD's .gitmodules names, by
// path, a relative URL resolved against repoURL as git does.
func (s *Stager) submoduleURLs(ctx context.Context, dir, repoURL string) (map[string]string, error) {
	out, err := s.git(ctx, dir, "config", "-z", "--blob", "HEAD:.gitmodules", "--list")
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("the tree holds a submodule and no readable .gitmodules: %w", err)
	}
	paths, urls := map[string]string{}, map[string]string{}
	for _, rec := range strings.Split(string(out), "\x00") {
		key, value, _ := strings.Cut(rec, "\n")
		name, ok := strings.CutPrefix(key, "submodule.")
		if !ok {
			continue
		}
		i := strings.LastIndex(name, ".")
		if i < 0 {
			continue
		}
		switch name[i+1:] {
		case "path":
			paths[name[:i]] = value
		case "url":
			urls[name[:i]] = value
		}
	}
	byPath := map[string]string{}
	for name, p := range paths {
		if u, ok := urls[name]; ok {
			byPath[p] = resolveURL(repoURL, u)
		}
	}
	return byPath, nil
}

// scpURL is git's scp-like form of an ssh URL, user@host:path.
var scpURL = regexp.MustCompile(`^[A-Za-z0-9_.-]+@([A-Za-z0-9.-]+):(.+)$`)

// resolveURL is rel against base when rel starts with ./ or ../, its https
// form when rel is scp-like, and rel as it is otherwise.
func resolveURL(base, rel string) string {
	if m := scpURL.FindStringSubmatch(rel); m != nil {
		return "https://" + m[1] + "/" + m[2]
	}
	if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") {
		return rel
	}
	base = strings.TrimSuffix(base, "/")
	if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
		u.Path = path.Join(u.Path, rel)
		return u.String()
	}
	return path.Join(base, rel)
}
