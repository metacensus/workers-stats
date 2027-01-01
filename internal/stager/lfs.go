package stager

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/metacensus/library-api/go/kit"
)

const lfsMedia = "application/vnd.git-lfs+json"

// lfsTimeout bounds one call to an LFS server.
const lfsTimeout = 10 * time.Minute

var lfsClient = kit.NewClient(lfsTimeout)

var lfsOID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// pointer is the LFS pointer a blob holds in a file's place.
type pointer struct {
	oid  string
	size int64
}

// parsePointer is the pointer data is, and whether it is one.
func parsePointer(data []byte) (pointer, bool) {
	var p pointer
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 3 || lines[0] != "version https://git-lfs.github.com/spec/v1" {
		return p, false
	}
	for _, l := range lines[1:] {
		key, value, _ := strings.Cut(l, " ")
		switch key {
		case "oid":
			oid, ok := strings.CutPrefix(value, "sha256:")
			if !ok || !lfsOID.MatchString(oid) {
				return p, false
			}
			p.oid = oid
		case "size":
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 {
				return p, false
			}
			p.size = n
		}
	}
	return p, p.oid != ""
}

// basicAuth is the Authorization value of the credential, the user name
// GitHub ignores beside a token.
func basicAuth(token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
}

type batchRequest struct {
	Operation string        `json:"operation"`
	Transfers []string      `json:"transfers"`
	Objects   []batchObject `json:"objects"`
}

type batchObject struct {
	OID     string `json:"oid"`
	Size    int64  `json:"size"`
	Actions map[string]struct {
		Href   string            `json:"href"`
		Header map[string]string `json:"header"`
	} `json:"actions,omitempty"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// lfsFetch is the content of p, read from the LFS server at endpoint: its
// batch API names a URL, and the credential goes to endpoint's server alone,
// whatever host the URL is on. The content is held to p's sha256 and size.
func (s *Stager) lfsFetch(ctx context.Context, endpoint string, p pointer) ([]byte, error) {
	body, err := json.Marshal(batchRequest{Operation: "download", Transfers: []string{"basic"}, Objects: []batchObject{{OID: p.oid, Size: p.size}}})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(endpoint, "/")+"/objects/batch", bytes.NewReader(body))
	if err != nil {
		return nil, s.redactErr(err)
	}
	req.Header.Set("Accept", lfsMedia)
	req.Header.Set("Content-Type", lfsMedia)
	if s.sendsTo(endpoint) {
		req.Header.Set("Authorization", basicAuth(s.Token))
	}
	resp, err := lfsClient.Do(req)
	if err != nil {
		return nil, s.redactErr(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("the LFS server answered %s to the batch for %s", resp.Status, p.oid)
	}
	var out struct {
		Objects []batchObject `json:"objects"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("the LFS batch for %s: %w", p.oid, err)
	}
	if len(out.Objects) != 1 || out.Objects[0].OID != p.oid {
		return nil, fmt.Errorf("the LFS batch for %s answered another object", p.oid)
	}
	o := out.Objects[0]
	if o.Error != nil {
		return nil, fmt.Errorf("the LFS server refused %s: %d %s", p.oid, o.Error.Code, o.Error.Message)
	}
	dl, ok := o.Actions["download"]
	if !ok {
		return nil, fmt.Errorf("the LFS server offered no download of %s", p.oid)
	}
	get, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.Href, nil)
	if err != nil {
		return nil, fmt.Errorf("the LFS download URL of %s is not a request", p.oid)
	}
	for k, v := range dl.Header {
		get.Header.Set(k, v)
	}
	if sameOrigin(dl.Href, endpoint) && s.sendsTo(dl.Href) && get.Header.Get("Authorization") == "" {
		get.Header.Set("Authorization", basicAuth(s.Token))
	}
	r, err := lfsClient.Do(get)
	if err != nil {
		// The URL may hold a signature: the error names the object alone.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("the LFS download of %s failed: %w", p.oid, err)
	}
	defer func() { _ = r.Body.Close() }()
	if r.StatusCode/100 != 2 {
		return nil, fmt.Errorf("the LFS store answered %s for %s", r.Status, p.oid)
	}
	data, err := kit.ReadAll(r.Body, p.size+1)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", p.oid, err)
	}
	sum := sha256.Sum256(data)
	if int64(len(data)) != p.size || hex.EncodeToString(sum[:]) != p.oid {
		return nil, fmt.Errorf("the LFS object %s is not the content its pointer names", p.oid)
	}
	return data, nil
}

// sendsTo is whether the credential goes to rawURL: it is the project's own
// origin, over https.
func (s *Stager) sendsTo(rawURL string) bool {
	if s.Token == "" {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !s.Insecure) {
		return false
	}
	return u.Scheme+"://"+u.Host == s.origin
}

func sameOrigin(a, b string) bool {
	ua, err := url.Parse(a)
	if err != nil {
		return false
	}
	ub, err := url.Parse(b)
	return err == nil && ua.Scheme == ub.Scheme && ua.Host == ub.Host
}
