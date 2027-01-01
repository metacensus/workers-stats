package project

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const lfsMedia = "application/vnd.git-lfs+json"

// LFSServer serves LFS's content over the batch API, each repository under
// /lfs/<its directory's name>, the objects from a host of their own, as a
// store behind an LFS server is. With Token set, its batch answers 401 to any
// other basic credential.
type LFSServer struct {
	*httptest.Server
	// Token is the credential the batch requires; empty requires none.
	Token string
	// Missing is the oid the batch answers an error for.
	Missing string

	blobs *httptest.Server
	mu    sync.Mutex
	auth  map[string]string
}

// NewLFSServer starts a server of LFS's content, stopped with the test.
func NewLFSServer(t *testing.T, token string) *LFSServer {
	t.Helper()
	l := &LFSServer{Token: token, auth: map[string]string{}}
	byOID := map[string][]byte{}
	for _, data := range LFS {
		sum := sha256.Sum256(data)
		byOID[hex.EncodeToString(sum[:])] = data
	}
	type action struct {
		Href string `json:"href"`
	}
	type object struct {
		OID     string            `json:"oid"`
		Size    int64             `json:"size"`
		Actions map[string]action `json:"actions,omitempty"`
		Error   *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error,omitempty"`
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /lfs/{repo}/objects/batch", func(w http.ResponseWriter, r *http.Request) {
		l.record("batch", r)
		if l.Token != "" && r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+l.Token)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var in struct {
			Operation string   `json:"operation"`
			Objects   []object `json:"objects"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Operation != "download" || len(in.Objects) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		o := in.Objects[0]
		if _, ok := byOID[o.OID]; !ok || o.OID == l.Missing {
			o.Error = &struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}{Code: 404, Message: "object does not exist"}
		} else {
			o.Actions = map[string]action{"download": {Href: l.blobs.URL + "/blob/" + o.OID}}
		}
		w.Header().Set("Content-Type", lfsMedia)
		out, err := json.Marshal(map[string]any{"objects": []object{o}})
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(out)
	})
	l.Server = httptest.NewServer(mux)
	t.Cleanup(l.Close)
	blobs := http.NewServeMux()
	blobs.HandleFunc("GET /blob/{oid}", func(w http.ResponseWriter, r *http.Request) {
		l.record("blob", r)
		_, _ = w.Write(byOID[r.PathValue("oid")])
	})
	l.blobs = httptest.NewServer(blobs)
	t.Cleanup(l.blobs.Close)
	return l
}

func (l *LFSServer) record(what string, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.auth[what] = r.Header.Get("Authorization")
}

// Auth is the Authorization header of the last "batch" or "blob" request.
func (l *LFSServer) Auth(what string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.auth[what]
}

// Endpoint is the LFS server of the repository at repoURL, a directory.
func (l *LFSServer) Endpoint(repoURL string) string {
	return l.URL + "/lfs/" + baseName(repoURL)
}
