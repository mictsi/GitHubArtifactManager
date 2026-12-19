package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func mockGitHub(t *testing.T, handler http.HandlerFunc) *github {
	t.Helper()
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	g := newGitHub("test-token")
	g.base = u
	return g
}
func waitJob(t *testing.T, i *inventory) {
	t.Helper()
	until := time.Now().Add(5 * time.Second)
	for time.Now().Before(until) {
		if !i.status().Job.Active {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("job timed out")
}
func TestInventoryLifecycle(t *testing.T) {
	var mu sync.Mutex
	deleted := []string{}
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("X-GitHub-Api-Version") != apiVersion {
			t.Error("missing authentication or version")
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			fmt.Fprint(w, `{"login":"tester"}`)
		case "/orgs/org/repos":
			if r.URL.Query().Get("page") != "2" && r.URL.Query().Get("type") != "private" {
				t.Error("missing private scope")
			}
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `[{"full_name":"org/second","private":true,"visibility":"private"},{"full_name":"org/public","private":false}]`)
			} else {
				w.Header().Set("Link", `</orgs/org/repos?page=2>; rel="next"`)
				fmt.Fprint(w, `[{"full_name":"org/first","private":true,"visibility":"private","permissions":{"push":true}}]`)
			}
		case "/repos/org/first/actions/artifacts":
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `{"artifacts":[{"id":22,"name":"second","size_in_bytes":500}]}`)
			} else {
				w.Header().Set("Link", `</repos/org/first/actions/artifacts?page=2>; rel="next"`)
				fmt.Fprint(w, `{"artifacts":[{"id":9007199254740993,"name":"first","size_in_bytes":1000,"workflow_run":{"id":9007199254740995,"head_branch":"main","head_sha":"abc"},"digest":"sha256:example"}]}`)
			}
		case "/repos/org/second/actions/artifacts":
			fmt.Fprint(w, `{"artifacts":[{"id":33,"name":"third","size_in_bytes":100,"expired":true}]}`)
		case "/repos/org/first/actions/runs/9007199254740995":
			fmt.Fprint(w, `{"name":"CI","conclusion":"success"}`)
		case "/repos/org/first/actions/artifacts/9007199254740993":
			if r.Method != http.MethodDelete {
				t.Error("not DELETE")
			}
			mu.Lock()
			deleted = append(deleted, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(204)
		case "/repos/org/second/actions/artifacts/33":
			w.WriteHeader(403)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	})
	i := newInventory(context.Background())
	i.makeAPI = func(string) *github { return g }
	if err := i.connect(context.Background(), "test-token"); err != nil {
		t.Fatal(err)
	}
	if err := i.startScan("organization", "org"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s := i.snapshot()
	if len(s.Repositories) != 2 || len(s.Artifacts) != 3 || len(s.Errors) != 0 {
		t.Fatalf("unexpected inventory %+v", s)
	}
	key := "org/first#9007199254740993"
	run, err := i.run(context.Background(), key)
	if err != nil || !strings.Contains(string(run), "success") {
		t.Fatalf("run: %s %v", run, err)
	}
	for _, bad := range []struct {
		keys    []string
		gen     uint64
		confirm string
	}{{[]string{key}, s.Generation, "delete"}, {[]string{key}, s.Generation - 1, "DELETE"}, {[]string{key, key}, s.Generation, "DELETE"}, {[]string{"unknown"}, s.Generation, "DELETE"}, {nil, s.Generation, "DELETE"}} {
		if err = i.startDelete(bad.keys, bad.gen, bad.confirm); err == nil {
			t.Fatal("accepted unsafe deletion")
		}
	}
	if err = i.startDelete([]string{key, "org/second#33"}, s.Generation, "DELETE"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s = i.snapshot()
	if len(s.Artifacts) != 2 || len(s.Outcomes) != 2 || s.Outcomes[0].Status != "deleted" || s.Outcomes[1].Status != "failed" {
		t.Fatalf("bad deletion result %+v", s)
	}
	mu.Lock()
	if len(deleted) != 1 {
		t.Errorf("expected exactly one successful deletion")
	}
	mu.Unlock()
	if err = i.logout(); err != nil {
		t.Fatal(err)
	}
	if s = i.snapshot(); s.Account != "" || len(s.Artifacts) != 0 || i.api != nil {
		t.Fatal("logout failed")
	}
}
func TestRateLimitStopsDeletion(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/1") {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(429)
			return
		}
		t.Error("unexpected request after rate limit")
		w.WriteHeader(500)
	})
	i := newInventory(context.Background())
	i.api = g
	i.account = "test"
	i.scope = scanScope{Kind: "organization", Owner: "test"}
	for _, id := range []string{"1", "2"} {
		key := "test/repo#" + id
		i.artifacts[key] = artifact{Key: key, ID: id, Repo: "test/repo", Metadata: json.RawMessage(`{}`)}
	}
	if err := i.startDelete([]string{"test/repo#1", "test/repo#2"}, 0, "DELETE"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s := i.snapshot()
	if len(s.Artifacts) != 2 || s.Outcomes[0].Status != "failed" || s.Outcomes[1].Status != "not attempted" {
		t.Fatalf("unexpected outcomes %+v", s.Outcomes)
	}
}
func TestPartialScan(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/test/repos":
			fmt.Fprint(w, `[{"full_name":"test/bad","private":true},{"full_name":"test/good","private":true}]`)
		case "/repos/test/bad/actions/artifacts":
			w.WriteHeader(403)
		case "/repos/test/good/actions/artifacts":
			fmt.Fprint(w, `{"artifacts":[]}`)
		default:
			w.WriteHeader(404)
		}
	})
	i := newInventory(context.Background())
	i.api = g
	if err := i.startScan("organization", "test"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s := i.snapshot()
	if len(s.Errors) != 1 || s.Job.Done != 2 || s.Job.Message != "Scan incomplete — review errors" {
		t.Fatalf("bad partial scan %+v", s)
	}
}
func TestPaginationRejectsForeignHost(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `<https://example.com/steal>; rel="next"`)
		fmt.Fprint(w, `[]`)
	})
	if err := g.pages(context.Background(), "/user/repos", "", func(json.RawMessage) error { return nil }); err == nil {
		t.Fatal("accepted foreign pagination URL")
	}
}
func TestPaginationLoop(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", `</user/repos>; rel="next"`)
		fmt.Fprint(w, `[]`)
	})
	if err := g.pages(context.Background(), "/user/repos", "", func(json.RawMessage) error { return nil }); err == nil {
		t.Fatal("accepted pagination loop")
	}
}
func TestNoRedirect(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Error("followed redirect")
		}
		w.Header().Set("Location", "/secret")
		w.WriteHeader(302)
	})
	if _, err := g.account(context.Background()); err == nil {
		t.Fatal("accepted redirect")
	}
}
func TestArtifactIDsAndValidation(t *testing.T) {
	a, err := parseArtifact("user/repo", json.RawMessage(`{"id":9007199254740993,"workflow_run":{"id":9007199254740995}}`))
	if err != nil || a.ID != "9007199254740993" || a.RunID != "9007199254740995" {
		t.Fatalf("ID precision lost: %+v %v", a, err)
	}
	for _, bad := range []string{`{"id":0}`, `{"id":1,"size_in_bytes":-1}`, `{"id":"bad"}`} {
		if _, err := parseArtifact("a/b", json.RawMessage(bad)); err == nil {
			t.Fatal("accepted invalid metadata")
		}
	}
	if validRepo("a/..") || validRepo("a/b/c") {
		t.Fatal("accepted unsafe repo name")
	}
}
func TestLocalRequestProtection(t *testing.T) {
	s := &server{inventory: newInventory(context.Background()), localToken: "local-secret", host: "127.0.0.1:1234", defaultOrg: "example-org"}
	cases := []struct {
		name, method, path, host, origin, site, token, content, body string
		code                                                         int
	}{{"wrong host", "GET", "/", "evil.com", "", "", "", "", "", 403}, {"cross origin", "GET", "/", "127.0.0.1:1234", "http://evil.com", "", "", "", "", 403}, {"cross site", "GET", "/", "127.0.0.1:1234", "", "cross-site", "", "", "", 403}, {"no session", "GET", "/api/status", "127.0.0.1:1234", "", "", "", "", "", 403}, {"valid status", "GET", "/api/status", "127.0.0.1:1234", "", "", "local-secret", "", "", 200}, {"wrong method", "GET", "/api/delete", "127.0.0.1:1234", "", "", "local-secret", "", "", 405}, {"bad content type", "POST", "/api/delete", "127.0.0.1:1234", "", "", "local-secret", "text/plain", "{}", 415}, {"bad JSON", "POST", "/api/delete", "127.0.0.1:1234", "", "", "local-secret", "application/json", "{} {}", 400}, {"unauthenticated scan", "POST", "/api/scan", "127.0.0.1:1234", "", "", "local-secret", "application/json", "{}", 409}, {"embedded index", "GET", "/", "127.0.0.1:1234", "", "", "", "", "", 200}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			r.Host = c.host
			r.Header.Set("Origin", c.origin)
			r.Header.Set("Sec-Fetch-Site", c.site)
			r.Header.Set("X-Local-Token", c.token)
			r.Header.Set("Content-Type", c.content)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != c.code {
				t.Fatalf("got %d want %d: %s", w.Code, c.code, w.Body.String())
			}
			if w.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("missing security headers")
			}
			if c.name == "embedded index" && (!strings.Contains(w.Body.String(), "local-secret") || strings.Contains(w.Body.String(), "__LOCAL_TOKEN__") || !strings.Contains(w.Body.String(), `content="example-org"`) || strings.Contains(w.Body.String(), "__DEFAULT_ORG__")) {
				t.Fatal("session token not inserted")
			}
			if c.name == "embedded index" && !strings.Contains(w.Body.String(), "v"+version) {
				t.Fatal("missing application version")
			}
		})
	}
}

func TestScanRequiresExplicitScope(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request without valid scope: %s", r.URL)
		w.WriteHeader(500)
	})
	i := newInventory(context.Background())
	i.api = g
	i.account = "tester"
	for _, c := range []scanScope{{}, {Kind: "all"}, {Kind: "organization"}, {Kind: "organization", Owner: "https://github.com/org"}, {Kind: "organization", Owner: "../other"}, {Kind: "personal", Owner: "other"}} {
		if err := i.startScan(c.Kind, c.Owner); err == nil {
			t.Fatalf("accepted invalid scope %+v", c)
		}
	}
	if i.status().Generation != 0 || i.status().Job.Active {
		t.Fatal("invalid scan changed inventory")
	}
}

func TestOrganizationBoundary(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/chosen/repos":
			fmt.Fprint(w, `[{"full_name":"chosen/good","private":true},{"full_name":"other/private","private":true}]`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(500)
		}
	})
	i := newInventory(context.Background())
	i.api = g
	i.account = "tester"
	if err := i.startScan("organization", "chosen"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s := i.snapshot()
	if len(s.Errors) != 1 || len(s.Artifacts) != 0 || len(s.Repositories) != 0 || s.Scope.Owner != "chosen" {
		t.Fatalf("foreign repository not rejected: %+v", s)
	}
	i.artifacts["other/private#1"] = artifact{Key: "other/private#1", Repo: "other/private", ID: "1"}
	if err := i.startDelete([]string{"other/private#1"}, s.Generation, "DELETE"); err == nil {
		t.Fatal("accepted foreign artifact")
	}
}

func TestScopeSwitchAndPersonal(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/orgs/Example/repos":
			fmt.Fprint(w, `[{"full_name":"example/repo","private":true},{"full_name":"example/public","private":false},{"full_name":"example/internal","private":true,"visibility":"internal"}]`)
		case "/repos/example/repo/actions/artifacts":
			fmt.Fprint(w, `{"artifacts":[{"id":42,"name":"org artifact"}]}`)
		case "/user/repos":
			if r.URL.Query().Get("affiliation") != "owner" || r.URL.Query().Get("visibility") != "private" {
				t.Error("personal query not scoped")
			}
			fmt.Fprint(w, `[{"full_name":"tester/repo","private":true}]`)
		case "/repos/tester/repo/actions/artifacts":
			fmt.Fprint(w, `{"artifacts":[{"id":43,"name":"personal artifact"}]}`)
		default:
			t.Errorf("unexpected path: %s", r.URL)
			w.WriteHeader(500)
		}
	})
	i := newInventory(context.Background())
	i.api = g
	i.account = "tester"
	if err := i.startScan("organization", "Example"); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s := i.snapshot()
	if len(s.Repositories) != 1 || len(s.Artifacts) != 1 || len(s.Errors) != 0 {
		t.Fatalf("bad org inventory %+v", s)
	}
	gen := s.Generation
	if err := i.startScan("personal", ""); err != nil {
		t.Fatal(err)
	}
	waitJob(t, i)
	s = i.snapshot()
	if len(s.Artifacts) != 1 || s.Artifacts[0].Repo != "tester/repo" || s.Scope.Owner != "tester" || s.Scope.Kind != "personal" || s.Generation == gen {
		t.Fatalf("bad personal inventory %+v", s)
	}
	if err := i.startDelete([]string{"example/repo#42"}, gen, "DELETE"); err == nil {
		t.Fatal("accepted stale selection")
	}
	if err := i.startDelete([]string{"example/repo#42"}, s.Generation, "DELETE"); err == nil {
		t.Fatal("accepted previous scope")
	}
}

func TestNormalizeToken(t *testing.T) {
	for _, value := range []string{"gho_test123", "\r\n gho_test123\n", `"gho_test123"`, "'gho_test123'", "Bearer gho_test123", `bearer "gho_test123"`, "\ufeffgho_test123"} {
		got, err := normalizeToken(value)
		if err != nil || got != "gho_test123" {
			t.Fatalf("valid test credential rejected: %v", err)
		}
	}
	for _, value := range []string{"", "gh auth token", "abc\nxyz", "abc\x00", "abc\u200b", `"abc`, strings.Repeat("a", 4097)} {
		if _, err := normalizeToken(value); err == nil {
			t.Fatal("invalid credential accepted")
		}
	}
}
func TestEnvironmentToken(t *testing.T) {
	t.Setenv("GH_TOKEN", "  ")
	t.Setenv("GITHUB_TOKEN", "second")
	if tok, source := environmentToken(); tok != "second" || source != "GITHUB_TOKEN" {
		t.Fatal("environment fallback failed")
	}
	t.Setenv("GH_TOKEN", "first")
	if tok, source := environmentToken(); tok != "first" || source != "GH_TOKEN" {
		t.Fatal("GH_TOKEN precedence failed")
	}
}
func TestCLIEnvironment(t *testing.T) {
	env := strings.Join(cliEnvironment([]string{"Path=test", "gh_token=secret", "GITHUB_TOKEN=secret", "GH_DEBUG=api", "GH_PROMPT_DISABLED=0"}), "\n")
	if env != "Path=test\nGH_PROMPT_DISABLED=1" {
		t.Fatal("CLI environment not isolated")
	}
}
func TestAuthFailureAndRetry(t *testing.T) {
	var succeed bool
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("unexpected auth request: %s", r.URL)
			w.WriteHeader(500)
			return
		}
		if !succeed {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"message":"sensitive error data"}`)
			return
		}
		fmt.Fprint(w, `{"login":"tester"}`)
	})
	i := newInventory(context.Background())
	i.makeAPI = func(string) *github { return g }
	if err := i.connect(context.Background(), "test-token"); err == nil {
		t.Fatal("accepted invalid credential")
	}
	s := i.status()
	if s.Account != "" || s.Job.Active || !strings.Contains(s.AuthError, "HTTP 401") || strings.Contains(s.AuthError, "sensitive error data") {
		t.Fatalf("unexpected auth status %+v", s)
	}
	succeed = true
	if err := i.connect(context.Background(), "test-token"); err != nil {
		t.Fatal(err)
	}
	if s = i.status(); s.Account != "tester" || s.AuthError != "" || s.Scope.Owner != "" {
		t.Fatalf("unexpected retry status %+v", s)
	}
}
func TestSSODiagnosticDoesNotLeakURL(t *testing.T) {
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-GitHub-SSO", "required; url=https://github.com/secret")
		w.WriteHeader(403)
	})
	_, err := g.account(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SSO") || strings.Contains(err.Error(), "secret") {
		t.Fatal("missing or unsafe SSO diagnosis")
	}
}

func TestCLIImport(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock executable uses a POSIX script")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
[ "$1 $2 $3 $4" = "auth token --hostname github.com" ] || exit 1
[ -z "$GH_TOKEN" ] && [ -z "$GITHUB_TOKEN" ] || exit 2
printf 'gho_mock123\n'
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("GH_TOKEN", "ignore")
	t.Setenv("GITHUB_TOKEN", "ignore")
	g := mockGitHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer gho_mock123" {
			t.Error("unexpected auth request")
			w.WriteHeader(401)
			return
		}
		fmt.Fprint(w, `{"login":"cli-user"}`)
	})
	i := newInventory(context.Background())
	i.makeAPI = func(tok string) *github { g.token = tok; return g }
	if err := i.connectCLI(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := i.status(); s.Account != "cli-user" || s.Scope.Owner != "" || s.Job.Active {
		t.Fatalf("unexpected auth state %+v", s)
	}
}
