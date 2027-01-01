package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ppc64le-cloud/build-bot/pkg/storage"
)

// The tests below cover the build dispatcher: GET and POST are routed to their
// handlers and a handler error becomes a 500. Client errors such as missing
// params currently surface as 500 too; this pins the existing behaviour.

func TestBuildGetErrorIs500(t *testing.T) {
	useFakeStore(t)

	rec := httptest.NewRecorder()
	build(rec, getRequest(http.MethodGet, "/build"))
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "project or commit param is missing") {
		t.Fatalf("got %d %q, want 500 mentioning the missing params", rec.Code, rec.Body.String())
	}
}

func TestBuildPostDryRunSuccess(t *testing.T) {
	useFakeStore(t)
	// A dry run must not call GitHub (asserted in TestHandlePostBuildDryRun).
	// The fake is only a safety net so a regression hits it instead of a nil client.
	useFakeGH(t)

	rec := httptest.NewRecorder()
	build(rec, multipartRequest(t, "/build?dryrun=1", fullForm, "a.tar.gz", []byte("x")))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %q, want 200", rec.Code, rec.Body.String())
	}
}

func TestBuildUnsupportedMethod(t *testing.T) {
	rec := httptest.NewRecorder()
	build(rec, getRequest(http.MethodPut, "/build"))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("got %d %q, want 405", rec.Code, rec.Body.String())
	}
}

func TestBuildHeadIsRoutedToGetHandler(t *testing.T) {
	store := useFakeStore(t)
	store.objs["proj/abc/build.yaml"] = []byte(testBuildYAML)
	store.heads["proj/abc/app.tar.gz"] = &storage.ObjectInfo{ContentLength: 5, ContentType: "application/gzip"}

	rec := httptest.NewRecorder()
	build(rec, getRequest(http.MethodHead, "/build?project=proj&commit=abc"))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Length") != "5" {
		t.Fatalf("got %d with Content-Length %q, want 200 and 5", rec.Code, rec.Header().Get("Content-Length"))
	}
}

func TestBuildPostErrorIs500(t *testing.T) {
	useFakeStore(t)
	useFakeGH(t)

	rec := httptest.NewRecorder()
	build(rec, multipartRequest(t, "/build", map[string]string{"source": "s"}, "a.tar.gz", []byte("x")))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("got %d %q, want 500", rec.Code, rec.Body.String())
	}
}
