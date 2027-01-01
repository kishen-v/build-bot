package main

// NOTE: these tests replace package-level globals (client, sess, owner, repo,
// mergeInterval, ...) and therefore must not use t.Parallel().

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-github/v32/github"

	"github.com/ppc64le-cloud/build-bot/pkg/storage"
)

// baseSHA is the commit every existing ref in the fake GitHub points at.
const baseSHA = "base-sha"

// alwaysFail, as fakeGH.mergeFailures, makes every merge attempt fail.
const alwaysFail = -1

// testBuildYAML is the build.yaml the bot stores for project "proj", commit "abc".
const testBuildYAML = `{"source":"s","commit":"abc","artifacts":["app.tar.gz"],"project":"proj"}`

// fullForm holds the required form fields of a POST /build request.
var fullForm = map[string]string{"source": "s", "commit": "abc", "project": "proj"}

func getRequest(method, target string) *http.Request {
	return httptest.NewRequest(method, target, nil)
}

// fakeStore is an in-memory storage.Storage.
type fakeStore struct {
	objs      map[string][]byte
	heads     map[string]*storage.ObjectInfo
	uploads   []string
	uploadErr error
}

func (f *fakeStore) Download(bucket, object string) ([]byte, error) {
	b, ok := f.objs[object]
	if !ok {
		return nil, fmt.Errorf("no such object %s", object)
	}
	return b, nil
}

func (f *fakeStore) Upload(bucket, object string, content []byte) error {
	if f.uploadErr != nil {
		return f.uploadErr
	}
	f.objs[object] = content
	f.uploads = append(f.uploads, object)
	return nil
}

func (f *fakeStore) Head(bucket, object string) (*storage.ObjectInfo, error) {
	info, ok := f.heads[object]
	if !ok {
		return nil, fmt.Errorf("no such object %s", object)
	}
	return info, nil
}

// useFakeStore installs a fresh fakeStore as the global sess.
func useFakeStore(t *testing.T) *fakeStore {
	t.Helper()
	f := &fakeStore{objs: map[string][]byte{}, heads: map[string]*storage.ObjectInfo{}}
	old := sess
	sess = f
	t.Cleanup(func() { sess = old })
	return f
}

type ghCall struct {
	Method, Path string // Path is relative to /repos/o/r/
	Body         []byte
}

func (c ghCall) String() string { return c.Method + " " + c.Path }

// fakeGH is a minimal fake of the GitHub REST endpoints build-bot uses. It
// records every request (including its body) so tests can assert on what was
// actually sent, not just which endpoints were hit.
type fakeGH struct {
	mu            sync.Mutex
	calls         []ghCall
	auth          string
	existing      map[string]bool // refs that exist, e.g. "heads/master"
	mergeFailures int             // merge attempts that fail before one succeeds; alwaysFail = never succeed
	failCreatePR  bool
	merges        int
	url           *url.URL
}

// useFakeGH starts a fake GitHub server and points the global client at it.
func useFakeGH(t *testing.T) *fakeGH {
	t.Helper()
	f := &fakeGH{existing: map[string]bool{"heads/master": true}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)

	u, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	f.url = u

	oldClient, oldOwner, oldRepo := client, owner, repo
	client = github.NewClient(nil)
	client.BaseURL = u
	owner, repo = "o", "r"
	t.Cleanup(func() { client, owner, repo = oldClient, oldOwner, oldRepo })
	return f
}

// callList returns the recorded calls as "METHOD path" strings.
func (f *fakeGH) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.String()
	}
	return out
}

func (f *fakeGH) mergeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.merges
}

func (f *fakeGH) lastAuth() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.auth
}

// decode unmarshals the body of the first recorded call whose "METHOD path"
// starts with prefix into v, failing the test if there is no such call.
func (f *fakeGH) decode(t *testing.T, prefix string, v interface{}) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c.String(), prefix) {
			if err := json.Unmarshal(c.Body, v); err != nil {
				t.Fatalf("decoding body of %q: %v (body %q)", c, err, c.Body)
			}
			return
		}
	}
	t.Fatalf("no call matching %q in %v", prefix, f.calls)
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (f *fakeGH) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/repos/o/r/")
	body, _ := io.ReadAll(r.Body)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, ghCall{Method: r.Method, Path: path, Body: body})
	f.auth = r.Header.Get("Authorization")

	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(path, "git/ref/"):
		name := strings.TrimPrefix(path, "git/ref/")
		if !f.existing[name] {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"ref": "refs/" + name, "object": map[string]string{"sha": baseSHA}})
	case r.Method == http.MethodPost && path == "git/refs":
		var req struct{ Ref, SHA string }
		json.Unmarshal(body, &req)
		writeJSON(w, http.StatusCreated, map[string]interface{}{"ref": req.Ref, "object": map[string]string{"sha": req.SHA}})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "commits/"):
		sha := strings.TrimPrefix(path, "commits/")
		writeJSON(w, http.StatusOK, map[string]interface{}{"sha": sha, "commit": map[string]string{"message": "m"}})
	case r.Method == http.MethodPost && path == "git/trees":
		writeJSON(w, http.StatusCreated, map[string]string{"sha": "tree-sha"})
	case r.Method == http.MethodPost && path == "git/commits":
		writeJSON(w, http.StatusCreated, map[string]string{"sha": "commit-sha"})
	case r.Method == http.MethodPatch && strings.HasPrefix(path, "git/refs/"):
		writeJSON(w, http.StatusOK, map[string]interface{}{"ref": "refs/" + strings.TrimPrefix(path, "git/refs/"), "object": map[string]string{"sha": "commit-sha"}})
	case r.Method == http.MethodPost && path == "pulls":
		if f.failCreatePR {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
			return
		}
		writeJSON(w, http.StatusCreated, map[string]interface{}{"number": 7, "html_url": "http://example.invalid/pull/7"})
	case r.Method == http.MethodPut && path == "pulls/7/merge":
		f.merges++
		if f.mergeFailures == alwaysFail || f.merges <= f.mergeFailures {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"message": "Base branch was modified"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"merged": true, "message": "ok"})
	case r.Method == http.MethodPatch && path == "pulls/7":
		writeJSON(w, http.StatusOK, map[string]interface{}{"number": 7, "state": "closed"})
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "git/refs/"):
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "unexpected " + r.Method + " " + path})
	}
}

// fastMerge makes mergePR retries near-instant for the duration of the test.
func fastMerge(t *testing.T) {
	t.Helper()
	old := mergeInterval
	mergeInterval = time.Millisecond
	t.Cleanup(func() { mergeInterval = old })
}

// assertCalls checks that got is exactly want (same calls, same order).
func assertCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("unexpected GitHub calls\n got: %q\nwant: %q", got, want)
	}
}

// repeat returns n copies of s.
func repeat(s string, n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = s
	}
	return out
}

// multipartRequest builds a POST /build request with the given form fields and
// one uploaded file (form field "file", named filename).
func multipartRequest(t *testing.T, target string, fields map[string]string, filename string, content []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if filename != "" {
		fw, err := mw.CreateFormFile("file", filename)
		if err != nil {
			t.Fatal(err)
		}
		fw.Write(content)
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}
