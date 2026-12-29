package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/google/go-github/v74/github"
	"github.com/xanzy/go-gitlab"
)

func setSkipInvalid(t *testing.T, v bool) {
	old := skipInvalidMergeRequests
	skipInvalidMergeRequests = v
	t.Cleanup(func() { skipInvalidMergeRequests = old })
}

// newPushTestProject returns a project with a local "github" remote that rejects branches
// containing "reject", and work for one good merge request (IID 1).
func newPushTestProject(t *testing.T) (*project, *git.Repository, *mrWork) {
	t.Helper()
	p, _ := newFetchTestProject(t)
	p.githubPath = []string{"o", "r"}
	p.project = &gitlab.Project{}

	dir := t.TempDir()
	remote, err := git.PlainInit(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	hook := "#!/bin/sh\ncase \"$1\" in *reject*) exit 1;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "hooks", "update"), []byte(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := p.repo.CreateRemote(&config.RemoteConfig{Name: "github", URLs: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	base := storeCommit(t, p.repo, "base")
	head := storeCommit(t, p.repo, "head", base)
	return p, remote, testWork(1, head, base, "good")
}

func testWork(iid int, source, target plumbing.Hash, name string) *mrWork {
	return &mrWork{mr: &gitlab.MergeRequest{IID: iid}, needsBranch: true, fromDiffRefs: true,
		sourceHash: source, targetHash: target, sourceRef: name + "-source", targetRef: name + "-target"}
}

func hasBranch(r *git.Repository, name string) bool {
	_, err := r.Reference(plumbing.NewBranchReferenceName(name), false)
	return err == nil
}

func TestMissingCommitsSkipOnlyThatMergeRequest(t *testing.T) {
	for _, count := range []int{1, 2} { // one and several missing commits must behave the same
		t.Run(fmt.Sprintf("missing=%d", count), func(t *testing.T) {
			p, remote, good := newPushTestProject(t)
			bad := testWork(2, plumbing.NewHash(strings.Repeat("1", 40)), good.targetHash, "bad")
			if count == 2 {
				bad.targetHash = plumbing.NewHash(strings.Repeat("2", 40))
			}
			checkOnlyBadSkipped(t, p, remote, good, bad)
		})
	}
}

func TestRejectedTemporaryBranchSkipsOnlyThatMergeRequest(t *testing.T) {
	p, remote, good := newPushTestProject(t)
	checkOnlyBadSkipped(t, p, remote, good, testWork(2, good.sourceHash, good.targetHash, "reject"))
}

func checkOnlyBadSkipped(t *testing.T, p *project, remote *git.Repository, good, bad *mrWork) {
	t.Helper()
	if err := p.pushTemporaryBranches(context.Background(), []*mrWork{good, bad}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !hasBranch(remote, "good-source") || bad.skip == "" || good.skip != "" {
		t.Errorf("good pushed = %v, bad.skip = %q, good.skip = %q", hasBranch(remote, "good-source"), bad.skip, good.skip)
	}
}

func TestWriteLimitNeverExceedsConfigured(t *testing.T) {
	ensureTestLogger()
	tr := newThrottlingTransport(nil, 100)
	tr.lowerWriteRate()
	if got := writesPerHour(tr.writes.Limit()); got > 100 {
		t.Errorf("limit = %d per hour, want at most 100", got)
	}
}

// migrateTwoOpenMergeRequests migrates MR 1 by firstAuthor and MR 2 by alice against fake servers
// and returns the bodies of the pull requests created. GitLab does not list the user "gone" and
// answers 403 for the user "forbidden".
func migrateTwoOpenMergeRequests(t *testing.T, firstAuthor string) []string {
	t.Helper()
	ensureTestLogger()
	oldCache, oldGl, oldGh, oldConcurrency := cache, gl, gh, mergeRequestConcurrency
	t.Cleanup(func() { cache, gl, gh, mergeRequestConcurrency = oldCache, oldGl, oldGh, oldConcurrency })
	cache = newObjectCache()
	mergeRequestConcurrency = 2

	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	glSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.URL.Query().Get("username")
		switch {
		case strings.HasSuffix(r.URL.Path, "/merge_requests"):
			mr := func(iid int, u, branch string) map[string]any {
				return map[string]any{"iid": iid, "title": "t", "state": "opened", "source_branch": branch, "target_branch": "main",
					"created_at": "2024-01-01T00:00:00Z", "author": map[string]any{"username": u, "name": "Name of " + u}}
			}
			reply(w, []any{mr(1, firstAuthor, "one"), mr(2, "alice", "two")})
		case strings.HasSuffix(r.URL.Path, "/users") && user == "forbidden":
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/users") && user == "alice":
			reply(w, []any{map[string]any{"username": "alice", "name": "alice"}})
		default:
			reply(w, []any{})
		}
	}))
	t.Cleanup(glSrv.Close)

	var mu sync.Mutex
	var bodies []string
	ghSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls") {
			data, _ := io.ReadAll(r.Body)
			mu.Lock()
			defer mu.Unlock()
			bodies = append(bodies, string(data))
			reply(w, map[string]any{"number": len(bodies), "state": "open"})
			return
		}
		reply(w, []any{})
	}))
	t.Cleanup(ghSrv.Close)

	var err error
	if gl, err = gitlab.NewClient("x", gitlab.WithBaseURL(glSrv.URL)); err != nil {
		t.Fatal(err)
	}
	if gh, err = github.NewClient(nil).WithEnterpriseURLs(ghSrv.URL, ghSrv.URL); err != nil {
		t.Fatal(err)
	}
	repo, err := git.Init(memory.NewStorage(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h := storeCommit(t, repo, "c")
	for _, name := range []string{"one", "two"} {
		if err := repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(name), h)); err != nil {
			t.Fatal(err)
		}
	}
	p := &project{repo: repo, project: &gitlab.Project{ID: 1, DefaultBranch: "main"}, defaultBranch: "main",
		gitlabPath: []string{"g", "n"}, githubPath: []string{"o", "r"}}
	p.migrateMergeRequests(context.Background())
	return bodies
}

func TestUnknownAuthorUsesGitlabName(t *testing.T) {
	setSkipInvalid(t, false)
	before := errCount.Load()
	bodies := migrateTwoOpenMergeRequests(t, "gone")
	if len(bodies) != 2 || !strings.Contains(bodies[0], "Name of gone") {
		t.Errorf("want two pull requests, the first naming the author; got %q", bodies)
	}
	if errCount.Load() != before {
		t.Error("an unknown author must not count as an error")
	}
}

func TestPrepareErrorStopsUnlessSkipInvalid(t *testing.T) {
	for _, skip := range []bool{false, true} {
		t.Run(fmt.Sprintf("skip=%v", skip), func(t *testing.T) {
			setSkipInvalid(t, skip)
			before := errCount.Load()
			want := 0
			if skip {
				want = 1
			}
			if got := migrateTwoOpenMergeRequests(t, "forbidden"); len(got) != want {
				t.Errorf("created %d pull requests, want %d", len(got), want)
			}
			if errCount.Load() == before {
				t.Error("a prepare error must be counted")
			}
		})
	}
}
