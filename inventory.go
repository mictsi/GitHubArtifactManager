package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type repository struct {
	Name     string `json:"name"`
	Archived bool   `json:"archived"`
	Push     *bool  `json:"push"`
	State    string `json:"state"`
}
type artifact struct {
	Key      string          `json:"key"`
	Repo     string          `json:"repo"`
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Size     int64           `json:"size"`
	Created  string          `json:"created"`
	Updated  string          `json:"updated"`
	Expires  string          `json:"expires"`
	Expired  bool            `json:"expired"`
	Branch   string          `json:"branch"`
	SHA      string          `json:"sha"`
	RunID    string          `json:"run_id"`
	Digest   string          `json:"digest"`
	Metadata json.RawMessage `json:"metadata"`
}
type issue struct {
	Repo    string `json:"repo"`
	Message string `json:"message"`
}
type outcome struct {
	Key     string `json:"key"`
	Repo    string `json:"repo"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Status  string `json:"status"`
	Message string `json:"message"`
}
type job struct {
	Kind    string `json:"kind"`
	Active  bool   `json:"active"`
	Done    int    `json:"done"`
	Total   int    `json:"total"`
	Message string `json:"message"`
}

// scanScope is the owner boundary for discovery and all inventory operations.
type scanScope struct {
	Kind  string `json:"kind"`
	Owner string `json:"owner"`
}

func (s scanScope) matches(repo string) bool {
	return (s.Kind == "organization" || s.Kind == "personal") && s.Owner != "" && validRepo(repo) && strings.EqualFold(strings.SplitN(repo, "/", 2)[0], s.Owner)
}

func (s scanScope) label() string {
	if s.Kind == "personal" {
		return "Personal: " + s.Owner
	}
	return "Organization: " + s.Owner
}

type status struct {
	Scope      scanScope `json:"scope"`
	Account    string    `json:"account"`
	AuthError  string    `json:"auth_error"`
	Generation uint64    `json:"generation"`
	Job        job       `json:"job"`
	ScannedAt  string    `json:"scanned_at"`
	Errors     []issue   `json:"errors"`
	Outcomes   []outcome `json:"outcomes"`
}
type snapshot struct {
	status
	Repositories []repository `json:"repositories"`
	Artifacts    []artifact   `json:"artifacts"`
}
type inventory struct {
	mu         sync.Mutex
	ctx        context.Context
	api        *github
	account    string
	authError  string
	scope      scanScope
	generation uint64
	job        job
	scannedAt  string
	repos      map[string]repository
	artifacts  map[string]artifact
	issues     []issue
	outcomes   []outcome
	makeAPI    func(string) *github
}

func newInventory(ctx context.Context) *inventory {
	return &inventory{ctx: ctx, job: job{Kind: "idle", Message: "Connect to GitHub to begin"}, repos: map[string]repository{}, artifacts: map[string]artifact{}, makeAPI: newGitHub}
}
func (i *inventory) statusLocked() status {
	return status{Scope: i.scope, Account: i.account, AuthError: i.authError, Generation: i.generation, Job: i.job, ScannedAt: i.scannedAt, Errors: append([]issue{}, i.issues...), Outcomes: append([]outcome{}, i.outcomes...)}
}
func (i *inventory) status() status { i.mu.Lock(); defer i.mu.Unlock(); return i.statusLocked() }
func (i *inventory) snapshot() snapshot {
	i.mu.Lock()
	defer i.mu.Unlock()
	s := snapshot{status: i.statusLocked(), Repositories: make([]repository, 0, len(i.repos)), Artifacts: make([]artifact, 0, len(i.artifacts))}
	for _, r := range i.repos {
		s.Repositories = append(s.Repositories, r)
	}
	for _, a := range i.artifacts {
		s.Artifacts = append(s.Artifacts, a)
	}
	sort.Slice(s.Repositories, func(a, b int) bool { return s.Repositories[a].Name < s.Repositories[b].Name })
	sort.Slice(s.Artifacts, func(a, b int) bool { return s.Artifacts[a].Key < s.Artifacts[b].Key })
	return s
}
func (i *inventory) resetLocked() {
	i.generation++
	i.scope = scanScope{}
	i.repos = map[string]repository{}
	i.artifacts = map[string]artifact{}
	i.issues = nil
	i.outcomes = nil
	i.scannedAt = ""
}

// Reserve authentication before reading any credential or contacting GitHub.
func (i *inventory) beginConnect() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.job.Active {
		return fmt.Errorf("another operation is in progress")
	}
	i.authError = ""
	i.job = job{Kind: "connect", Active: true, Message: "Validating GitHub credentials"}
	return nil
}

func (i *inventory) connect(ctx context.Context, token string) error {
	if err := i.beginConnect(); err != nil {
		return err
	}
	return i.finishConnect(ctx, token, nil)
}

func (i *inventory) connectCLI(ctx context.Context) error {
	if err := i.beginConnect(); err != nil {
		return err
	}
	token, err := readCLIToken(ctx)
	return i.finishConnect(ctx, token, err)
}

func (i *inventory) finishConnect(ctx context.Context, token string, err error) error {
	var g *github
	var account string
	if err == nil {
		token, err = normalizeToken(token)
	}
	if err == nil {
		g = i.makeAPI(token)
		account, err = g.account(ctx)
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if err != nil {
		i.authError = err.Error()
		i.job = job{Kind: "idle", Message: "Authentication failed — " + i.authError}
		return err
	}
	i.resetLocked()
	i.api = g
	i.account = account
	i.authError = ""
	i.job = job{Kind: "idle", Message: "Choose an organization, then scan"}
	log.Printf("Authenticated as %s", account)
	return nil
}
func (i *inventory) logout() error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.job.Active {
		return fmt.Errorf("another operation is in progress")
	}
	i.api = nil
	i.account = ""
	i.authError = ""
	i.resetLocked()
	i.job = job{Kind: "idle", Message: "Connect to GitHub to begin"}
	return nil
}
func parseRepo(raw json.RawMessage) (repository, bool, error) {
	var r struct {
		FullName    string `json:"full_name"`
		Private     bool   `json:"private"`
		Visibility  string `json:"visibility"`
		Archived    bool   `json:"archived"`
		Permissions struct {
			Push *bool `json:"push"`
		} `json:"permissions"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return repository{}, false, fmt.Errorf("invalid repository metadata")
	}
	if !r.Private || (r.Visibility != "" && r.Visibility != "private") {
		return repository{}, false, nil
	}
	if !validRepo(r.FullName) {
		return repository{}, false, fmt.Errorf("invalid repository name")
	}
	return repository{r.FullName, r.Archived, r.Permissions.Push, "pending"}, true, nil
}
func parseArtifact(repo string, raw json.RawMessage) (artifact, error) {
	var a struct {
		ID      int64  `json:"id"`
		Name    string `json:"name"`
		Size    int64  `json:"size_in_bytes"`
		Created string `json:"created_at"`
		Updated string `json:"updated_at"`
		Expires string `json:"expires_at"`
		Expired bool   `json:"expired"`
		Digest  string `json:"digest"`
		Run     struct {
			ID     int64  `json:"id"`
			Branch string `json:"head_branch"`
			SHA    string `json:"head_sha"`
		} `json:"workflow_run"`
	}
	if json.Unmarshal(raw, &a) != nil || a.ID <= 0 || a.Size < 0 {
		return artifact{}, fmt.Errorf("invalid artifact metadata")
	}
	id := strconv.FormatInt(a.ID, 10)
	runID := ""
	if a.Run.ID > 0 {
		runID = strconv.FormatInt(a.Run.ID, 10)
	}
	return artifact{repo + "#" + id, repo, id, a.Name, a.Size, a.Created, a.Updated, a.Expires, a.Expired, a.Run.Branch, a.Run.SHA, runID, a.Digest, raw}, nil
}
func (i *inventory) startScan(kind, owner string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.job.Active {
		return fmt.Errorf("another operation is in progress")
	}
	if i.api == nil {
		return fmt.Errorf("connect to GitHub first")
	}
	owner = strings.TrimSpace(owner)
	scope := scanScope{Kind: kind, Owner: owner}
	switch kind {
	case "organization":
		if !orgPattern.MatchString(owner) {
			return fmt.Errorf("enter a valid GitHub organization login (not a URL)")
		}
	case "personal":
		if owner != "" || !validRepo(i.account+"/placeholder") {
			return fmt.Errorf("personal scope must use the authenticated account")
		}
		scope.Owner = i.account
	default:
		return fmt.Errorf("choose an organization or personal repositories explicitly")
	}
	i.resetLocked()
	i.scope = scope
	i.job = job{Kind: "scan", Active: true, Message: "Discovering private repositories — " + scope.label()}
	log.Printf("Scanning %s", scope.label())
	go i.scan(i.api, scope)
	return nil
}
func (i *inventory) scan(g *github, scope scanScope) {
	defer func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		i.scannedAt = time.Now().UTC().Format(time.RFC3339Nano)
		i.job.Active = false
		i.job.Message = "Scan complete"
		if len(i.issues) > 0 || i.job.Done < i.job.Total {
			i.job.Message = "Scan incomplete — review errors"
		}
		log.Printf("Scan finished: %d repositories, %d artifacts, %d issues", len(i.repos), len(i.artifacts), len(i.issues))
	}()
	repos := map[string]repository{}
	err := g.repositories(i.ctx, scope, func(raw json.RawMessage) error {
		r, ok, err := parseRepo(raw)
		if err != nil {
			return err
		}
		if ok {
			if !scope.matches(r.Name) {
				return fmt.Errorf("GitHub returned a private repository outside the requested owner scope; scan stopped")
			}
			repos[r.Name] = r
		}
		return nil
	})
	if err != nil {
		i.mu.Lock()
		i.issues = append(i.issues, issue{"Repository discovery", err.Error()})
		i.mu.Unlock()
		return
	}
	names := make([]string, 0, len(repos))
	for n := range repos {
		names = append(names, n)
	}
	sort.Strings(names)
	i.mu.Lock()
	i.repos = repos
	i.job.Total = len(names)
	i.mu.Unlock()
	for _, name := range names {
		i.mu.Lock()
		i.job.Message = "Scanning " + name
		i.mu.Unlock()
		entries := map[string]artifact{}
		err := g.artifacts(i.ctx, name, func(raw json.RawMessage) error {
			a, e := parseArtifact(name, raw)
			if e == nil {
				entries[a.Key] = a
			}
			return e
		})
		i.mu.Lock()
		r := i.repos[name]
		if err != nil {
			r.State = "error"
			i.issues = append(i.issues, issue{name, err.Error()})
			log.Printf("Scan issue %s: %s", name, err)
		} else {
			r.State = "ok"
			for k, a := range entries {
				i.artifacts[k] = a
			}
		}
		i.repos[name] = r
		i.job.Done++
		i.mu.Unlock()
		if fatalAPI(err) || i.ctx.Err() != nil {
			break
		}
	}
}
func (i *inventory) startDelete(keys []string, generation uint64, confirmation string) error {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.job.Active {
		return fmt.Errorf("another operation is in progress")
	}
	if i.api == nil {
		return fmt.Errorf("connect to GitHub first")
	}
	if generation != i.generation {
		return fmt.Errorf("inventory changed; refresh and select again")
	}
	if confirmation != "DELETE" || len(keys) == 0 {
		return fmt.Errorf("explicit selection and DELETE confirmation required")
	}
	selected := make([]artifact, 0, len(keys))
	seen := map[string]bool{}
	for _, k := range keys {
		a, ok := i.artifacts[k]
		if !ok || seen[k] || !i.scope.matches(a.Repo) {
			return fmt.Errorf("unknown or duplicate selection; refresh and select again")
		}
		seen[k] = true
		selected = append(selected, a)
	}
	i.job = job{Kind: "delete", Active: true, Total: len(selected), Message: "Deleting selected artifacts…"}
	i.outcomes = nil
	go i.delete(i.api, selected)
	return nil
}
func (i *inventory) delete(g *github, selected []artifact) {
	stop := false
	failed := false
	for _, a := range selected {
		i.mu.Lock()
		i.job.Message = "Deleting " + a.Repo + " / " + a.Name
		i.mu.Unlock()
		o := outcome{Key: a.Key, Repo: a.Repo, ID: a.ID, Name: a.Name, Size: a.Size}
		if stop || i.ctx.Err() != nil {
			o.Status = "not attempted"
			o.Message = "Stopped after authentication, connection, cancellation or rate limit failure."
		} else {
			err := g.delete(i.ctx, a)
			if err == nil {
				o.Status = "deleted"
				o.Message = "GitHub confirmed HTTP 204"
				log.Printf("Deleted %s (%d bytes)", a.Key, a.Size)
			} else {
				o.Status = "failed"
				o.Message = err.Error()
				stop = fatalAPI(err)
				log.Printf("Deletion failed %s: %s", a.Key, err)
			}
		}
		i.mu.Lock()
		if o.Status == "deleted" {
			delete(i.artifacts, a.Key)
		} else {
			failed = true
		}
		i.outcomes = append(i.outcomes, o)
		i.job.Done++
		i.mu.Unlock()
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	i.generation++
	i.job.Active = false
	i.job.Message = "Selected artifacts deleted"
	if failed {
		i.job.Message = "Deletion finished — review results"
	}
}
func (i *inventory) run(ctx context.Context, key string) (json.RawMessage, error) {
	i.mu.Lock()
	a, ok := i.artifacts[key]
	g := i.api
	busy := i.job.Active
	inScope := i.scope.matches(a.Repo)
	i.mu.Unlock()
	if busy || g == nil || !ok || !inScope || a.RunID == "" {
		return nil, fmt.Errorf("workflow metadata unavailable; finish any active operation and refresh")
	}
	return g.run(ctx, a)
}
