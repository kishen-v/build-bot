package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ppc64le-cloud/build-bot/pkg/storage"
)

func TestHandleGetBuildErrors(t *testing.T) {
	const target = "/build?project=proj&commit=abc"
	tests := map[string]struct {
		method string
		target string
		objs   map[string][]byte
	}{
		"missing project": {target: "/build?commit=abc"},
		"missing commit":  {target: "/build?project=proj"},
		"build.yaml not in storage": {
			target: target,
		},
		"build.yaml is not valid JSON": {
			target: target,
			objs:   map[string][]byte{"proj/abc/build.yaml": []byte("not json")},
		},
		"no artifacts": {
			target: target,
			objs:   map[string][]byte{"proj/abc/build.yaml": []byte(`{"artifacts":[]}`)},
		},
		"GET: artifact not in storage": {
			target: target,
			objs:   map[string][]byte{"proj/abc/build.yaml": []byte(testBuildYAML)},
		},
		"HEAD: artifact not in storage": {
			method: http.MethodHead,
			target: target,
			objs:   map[string][]byte{"proj/abc/build.yaml": []byte(testBuildYAML)},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			store := useFakeStore(t)
			for k, v := range tc.objs {
				store.objs[k] = v
			}
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			rec := httptest.NewRecorder()
			if err := handleGetBuild(rec, getRequest(method, tc.target)); err == nil {
				t.Fatal("expected an error, got nil")
			}
			if rec.Body.Len() != 0 {
				t.Errorf("an error must not write a response body, got %q", rec.Body.String())
			}
		})
	}
}

func TestHandleGetBuildGet(t *testing.T) {
	store := useFakeStore(t)
	data := []byte("artifact-bytes")
	store.objs["proj/abc/build.yaml"] = []byte(testBuildYAML)
	store.objs["proj/abc/app.tar.gz"] = data

	rec := httptest.NewRecorder()
	if err := handleGetBuild(rec, getRequest(http.MethodGet, "/build?project=proj&commit=abc")); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != string(data) {
		t.Errorf("body = %q, want %q", rec.Body.String(), data)
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=app.tar.gz" {
		t.Errorf("Content-Disposition = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(data)) {
		t.Errorf("Content-Length = %q, want %d", got, len(data))
	}
}

func TestHandleGetBuildHead(t *testing.T) {
	store := useFakeStore(t)
	store.objs["proj/abc/build.yaml"] = []byte(testBuildYAML)
	store.heads["proj/abc/app.tar.gz"] = &storage.ObjectInfo{ContentLength: 1234, ContentType: "application/gzip"}

	rec := httptest.NewRecorder()
	if err := handleGetBuild(rec, getRequest(http.MethodHead, "/build?project=proj&commit=abc")); err != nil {
		t.Fatal(err)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("HEAD returned a body: %q", rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/gzip" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Content-Length"); got != "1234" {
		t.Errorf("Content-Length = %q, want 1234", got)
	}
}

func TestHandlePostBuildMissingFields(t *testing.T) {
	store := useFakeStore(t)
	gh := useFakeGH(t)

	for _, missing := range []string{"source", "commit", "project"} {
		fields := map[string]string{}
		for k, v := range fullForm {
			if k != missing {
				fields[k] = v
			}
		}
		if err := handlePostBuild(multipartRequest(t, "/build", fields, "a.tar.gz", []byte("x"))); err == nil {
			t.Errorf("missing %s: expected an error, got nil", missing)
		}
	}
	if len(store.uploads) != 0 || len(gh.callList()) != 0 {
		t.Errorf("invalid requests must not touch storage or GitHub: uploads=%v calls=%v", store.uploads, gh.callList())
	}
}

func TestHandlePostBuildDryRun(t *testing.T) {
	store := useFakeStore(t)
	gh := useFakeGH(t)

	if err := handlePostBuild(multipartRequest(t, "/build?dryrun=1", fullForm, "a.tar.gz", []byte("x"))); err != nil {
		t.Fatal(err)
	}
	if len(store.uploads) != 0 || len(gh.callList()) != 0 {
		t.Errorf("dry run must not touch storage or GitHub: uploads=%v calls=%v", store.uploads, gh.callList())
	}
}

func TestHandlePostBuildSuccess(t *testing.T) {
	store := useFakeStore(t)
	gh := useFakeGH(t)
	fastMerge(t)

	if err := handlePostBuild(multipartRequest(t, "/build", fullForm, "a.tar.gz", []byte("payload"))); err != nil {
		t.Fatal(err)
	}

	// Storage: the artifact, and build.yaml describing it.
	if got := string(store.objs["proj/abc/a.tar.gz"]); got != "payload" {
		t.Errorf("uploaded artifact = %q, want payload", got)
	}
	buildYAML := store.objs["proj/abc/build.yaml"]
	var b Build
	if err := json.Unmarshal(buildYAML, &b); err != nil {
		t.Fatalf("build.yaml is not valid JSON: %v", err)
	}
	if b.Source != "s" || b.Commit != "abc" || b.Project != "proj" || len(b.Artifacts) != 1 || b.Artifacts[0] != "a.tar.gz" {
		t.Errorf("unexpected build.yaml content: %+v", b)
	}

	// GitHub: the temporary branch that is created must be the one that is
	// updated, used as the PR head and deleted; master must never be modified.
	var created struct{ Ref string }
	gh.decode(t, "POST git/refs", &created)
	branch := strings.TrimPrefix(created.Ref, "refs/heads/")
	if branch == "" || branch == created.Ref || branch == "master" {
		t.Fatalf("unexpected temporary branch ref %q", created.Ref)
	}
	calls := gh.callList()
	for _, want := range []string{"PATCH git/refs/heads/" + branch, "PUT pulls/7/merge", "DELETE git/refs/heads/" + branch} {
		if !slices.Contains(calls, want) {
			t.Errorf("missing call %q in %q", want, calls)
		}
	}
	for _, c := range calls {
		if !strings.HasPrefix(c, "GET ") && strings.HasSuffix(c, "heads/master") {
			t.Errorf("master must not be modified, got %q", c)
		}
	}

	// The committed tree holds build.yaml at <project>/build.yaml, on top of the
	// base commit, and the branch is moved to the new commit.
	var tree struct {
		Tree []struct{ Path, Content string }
	}
	gh.decode(t, "POST git/trees", &tree)
	if len(tree.Tree) != 1 || tree.Tree[0].Path != "proj/build.yaml" || tree.Tree[0].Content != string(buildYAML) {
		t.Errorf("unexpected tree: %+v", tree)
	}
	var commit struct{ Parents []string }
	gh.decode(t, "POST git/commits", &commit)
	if len(commit.Parents) != 1 || commit.Parents[0] != baseSHA {
		t.Errorf("commit parents = %v, want [%s]", commit.Parents, baseSHA)
	}
	var update struct{ SHA string }
	gh.decode(t, "PATCH git/refs/", &update)
	if update.SHA != "commit-sha" {
		t.Errorf("branch moved to %q, want the new commit", update.SHA)
	}
	var pr struct{ Head, Base string }
	gh.decode(t, "POST pulls", &pr)
	if pr.Head != branch || pr.Base != "master" {
		t.Errorf("PR is %s <- %s, want master <- %s", pr.Base, pr.Head, branch)
	}
}

func TestHandlePostBuildUploadFails(t *testing.T) {
	store := useFakeStore(t)
	store.uploadErr = errors.New("boom")
	gh := useFakeGH(t)

	if err := handlePostBuild(multipartRequest(t, "/build", fullForm, "a.tar.gz", []byte("x"))); err == nil {
		t.Fatal("expected an error, got nil")
	}
	if len(gh.callList()) != 0 {
		t.Errorf("GitHub must not be called after an upload failure: %v", gh.callList())
	}
}

// A GitHub failure must surface as an error, not be reported as success.
func TestHandlePostBuildGitHubFailure(t *testing.T) {
	tests := map[string]func(*fakeGH){
		"base branch missing": func(gh *fakeGH) { delete(gh.existing, "heads/master") },
		"PR creation fails":   func(gh *fakeGH) { gh.failCreatePR = true },
	}
	for name, breakGH := range tests {
		t.Run(name, func(t *testing.T) {
			useFakeStore(t)
			gh := useFakeGH(t)
			fastMerge(t)
			breakGH(gh)

			if err := handlePostBuild(multipartRequest(t, "/build", fullForm, "a.tar.gz", []byte("x"))); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

func TestGetRefExisting(t *testing.T) {
	gh := useFakeGH(t)
	gh.existing["heads/feature"] = true

	ref, err := getRef("master", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if ref.GetRef() != "refs/heads/feature" {
		t.Errorf("ref = %q", ref.GetRef())
	}
	assertCalls(t, gh.callList(), "GET git/ref/heads/feature")
}

func TestGetRefCreatesFromBase(t *testing.T) {
	gh := useFakeGH(t)

	ref, err := getRef("master", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if ref.GetRef() != "refs/heads/feature" || ref.GetObject().GetSHA() != baseSHA {
		t.Errorf("ref = %q sha = %q", ref.GetRef(), ref.GetObject().GetSHA())
	}
	assertCalls(t, gh.callList(), "GET git/ref/heads/feature", "GET git/ref/heads/master", "POST git/refs")
}

func TestGetRefBaseMissing(t *testing.T) {
	gh := useFakeGH(t)
	delete(gh.existing, "heads/master")

	if _, err := getRef("master", "feature"); err == nil {
		t.Fatal("expected an error, got nil")
	}
}

func TestGetFileContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}

	name, b, err := getFileContent(path)
	if err != nil || name != path || string(b) != "hello" {
		t.Errorf("single: name=%q content=%q err=%v", name, b, err)
	}

	name, b, err = getFileContent(path + ":dir/target.txt")
	if err != nil || name != "dir/target.txt" || string(b) != "hello" {
		t.Errorf("local:target: name=%q content=%q err=%v", name, b, err)
	}

	if _, _, err := getFileContent(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file: err = %v, want os.ErrNotExist", err)
	}
}

func TestMergePRRetriesThenSucceeds(t *testing.T) {
	gh := useFakeGH(t)
	gh.mergeFailures = 1
	fastMerge(t)

	if err := mergePR(7); err != nil {
		t.Fatal(err)
	}
	if got := gh.mergeCount(); got != 2 {
		t.Errorf("merge attempts = %d, want 2", got)
	}
}

func TestCreatePRSuccess(t *testing.T) {
	gh := useFakeGH(t)
	fastMerge(t)
	subject, desc, base, branch := "subj", "desc", "master", "feature"

	if err := createPR(&subject, &desc, &base, &branch); err != nil {
		t.Fatal(err)
	}
	// Exact list: a successful merge must not close the PR or touch other refs.
	assertCalls(t, gh.callList(), "POST pulls", "PUT pulls/7/merge", "DELETE git/refs/heads/feature")
}

func TestCreatePRMergeFailsCleansUp(t *testing.T) {
	gh := useFakeGH(t)
	gh.mergeFailures = alwaysFail
	fastMerge(t)
	subject, desc, base, branch := "subj", "desc", "master", "feature"

	if err := createPR(&subject, &desc, &base, &branch); err == nil {
		t.Fatal("expected an error, got nil")
	}
	// The retry budget (6 merge attempts) is part of the contract, so it is
	// asserted as a literal rather than via mergeAttempts.
	want := append([]string{"POST pulls"}, repeat("PUT pulls/7/merge", 6)...)
	want = append(want, "PATCH pulls/7", "DELETE git/refs/heads/feature")
	assertCalls(t, gh.callList(), want...)

	var closed struct{ State string }
	gh.decode(t, "PATCH pulls/7", &closed)
	if closed.State != "closed" {
		t.Errorf("PR state sent on cleanup = %q, want closed", closed.State)
	}
}

func TestCreatePRCreateFailsDeletesBranch(t *testing.T) {
	gh := useFakeGH(t)
	gh.failCreatePR = true
	subject, desc, base, branch := "subj", "desc", "master", "feature"

	if err := createPR(&subject, &desc, &base, &branch); err == nil {
		t.Fatal("expected an error, got nil")
	}
	assertCalls(t, gh.callList(), "POST pulls", "DELETE git/refs/heads/feature")
}

func TestGitInit(t *testing.T) {
	oldPath := tokenPath
	t.Cleanup(func() { tokenPath = oldPath })

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("  file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := map[string]struct {
		env, path string
		wantAuth  string // empty means an error is expected
	}{
		"env token":                {env: "env-token", wantAuth: "Bearer env-token"},
		"env overrides token file": {env: "env-token", path: tokenFile, wantAuth: "Bearer env-token"},
		"token file is trimmed":    {path: tokenFile, wantAuth: "Bearer file-token"},
		"no token configured":      {},
		"unreadable token file":    {path: filepath.Join(dir, "missing")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			gh := useFakeGH(t)
			t.Setenv("GITHUB_AUTH_TOKEN", tc.env)
			tokenPath = tc.path

			err := gitInit()
			if tc.wantAuth == "" {
				if err == nil {
					t.Fatal("expected an error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			client.BaseURL = gh.url
			if _, _, err := client.Git.GetRef(ctx, owner, repo, "refs/heads/master"); err != nil {
				t.Fatal(err)
			}
			if got := gh.lastAuth(); got != tc.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
			}
		})
	}
}
