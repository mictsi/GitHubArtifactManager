package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const apiVersion = "2026-03-10"
const maxResponse = 64 << 20

var orgPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
var repoPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
var nextPattern = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="next"`)

type apiError struct {
	status  int
	limited bool
	message string
}

func (e *apiError) Error() string { return e.message }
func fatalAPI(err error) bool {
	var e *apiError
	return errors.As(err, &e) && (e.status == 401 || e.limited || e.status == 0)
}

type github struct {
	base  *url.URL
	token string
	http  *http.Client
}

func newGitHub(token string) *github {
	base, _ := url.Parse("https://api.github.com")
	return &github{base: base, token: token, http: &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (g *github) request(ctx context.Context, method, path string, dst any) (http.Header, error) {
	u, err := url.Parse(path)
	if err != nil {
		return nil, fmt.Errorf("invalid API URL")
	}
	u = g.base.ResolveReference(u)
	if u.Scheme != g.base.Scheme || u.Host != g.base.Host || u.User != nil || u.Fragment != "" {
		return nil, fmt.Errorf("rejected unexpected API URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("invalid API request")
	}
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "GitHub-Artifact-Manager/"+version)
	resp, err := g.http.Do(req)
	if err != nil {
		message := "Could not reach api.github.com. Check internet access, firewall and proxy settings."
		var dns *net.DNSError
		var cert *tls.CertificateVerificationError
		var unknown x509.UnknownAuthorityError
		var netErr net.Error
		switch {
		case errors.Is(err, context.Canceled):
			message = "GitHub request cancelled."
		case errors.As(err, &dns):
			message = "DNS lookup failed. Check DNS and proxy settings."
		case errors.As(err, &cert) || errors.As(err, &unknown):
			message = "TLS certificate verification failed. Check the trusted CA certificates or corporate HTTPS proxy."
		case errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()):
			message = "GitHub request timed out. Check network and proxy connectivity."
		}
		return nil, &apiError{message: message}
	}
	defer resp.Body.Close()
	expected := http.StatusOK
	if method == http.MethodDelete {
		expected = http.StatusNoContent
	}
	if resp.StatusCode != expected {
		limited := resp.StatusCode == 429 || resp.StatusCode == 403 && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "")
		msg := map[int]string{401: "Invalid or expired token. Sign in again.", 403: "Access denied or rate limited. Check Actions permissions and organization SSO.", 404: "Not found or inaccessible. Refresh inventory.", 429: "Rate limited. Retry later."}[resp.StatusCode]
		if msg == "" {
			msg = "Unexpected GitHub response."
		}
		// Use structured response indicators, never echo arbitrary response bodies
		// or headers that could include credentials or SSO authorization URLs.
		if resp.StatusCode == 403 || resp.StatusCode == 404 {
			if strings.HasPrefix(strings.ToLower(resp.Header.Get("X-GitHub-SSO")), "required") {
				msg = "Organization SAML SSO authorization is required. Authorize this credential in GitHub settings."
			} else if resp.StatusCode == 403 && !limited {
				var body struct {
					Message string `json:"message"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&body) == nil {
					m := strings.ToLower(body.Message)
					switch {
					case strings.Contains(m, "resource not accessible"):
						msg = "Token does not have the required permissions for this endpoint. Check repository access and Actions permissions."
					case strings.Contains(m, "ip allow list") || strings.Contains(m, "ip allowlist"):
						msg = "GitHub organization IP allow-list policy denied access. Connect from an authorized network."
					case strings.Contains(m, "saml") || strings.Contains(m, "single sign-on"):
						msg = "Organization SSO authorization is required. Authorize the token or GitHub CLI in GitHub settings."
					case strings.Contains(m, "oauth app access restrictions"):
						msg = "Organization OAuth app access restrictions denied access. Request organization approval for GitHub CLI."
					}
				}
			}
		}
		if resp.StatusCode == 401 && u.Path == "/user" {
			msg = "GitHub rejected the credential. Check that the token is valid, not expired or revoked, and belongs to github.com. GitHub App installation tokens and workflow-only tokens cannot sign in as a user."
		}
		if limited {
			if n, e := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); e == nil {
				msg += " Rate limit reset: " + time.Unix(n, 0).UTC().Format(time.RFC3339)
			}
			if n, e := strconv.Atoi(resp.Header.Get("Retry-After")); e == nil {
				msg += fmt.Sprintf(" Retry after %d seconds.", n)
			}
		}
		return nil, &apiError{status: resp.StatusCode, limited: limited, message: fmt.Sprintf("HTTP %d: %s", resp.StatusCode, msg)}
	}
	if dst != nil {
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if err != nil || len(b) > maxResponse {
			return nil, fmt.Errorf("GitHub response could not be read or exceeded limit")
		}
		if err = json.Unmarshal(b, dst); err != nil {
			return nil, fmt.Errorf("unexpected GitHub JSON response")
		}
	}
	return resp.Header, nil
}
func (g *github) pages(ctx context.Context, path, field string, consume func(json.RawMessage) error) error {
	seen := map[string]bool{}
	for path != "" {
		if seen[path] || len(seen) >= 10000 {
			return fmt.Errorf("pagination loop or limit exceeded")
		}
		seen[path] = true
		var raw json.RawMessage
		h, err := g.request(ctx, http.MethodGet, path, &raw)
		if err != nil {
			return err
		}
		if field != "" {
			var object map[string]json.RawMessage
			if json.Unmarshal(raw, &object) != nil {
				return fmt.Errorf("invalid list response")
			}
			raw = object[field]
		}
		var items []json.RawMessage
		if json.Unmarshal(raw, &items) != nil || items == nil {
			return fmt.Errorf("invalid list response")
		}
		for _, item := range items {
			if err = consume(item); err != nil {
				return err
			}
		}
		path = ""
		if m := nextPattern.FindStringSubmatch(strings.Join(h.Values("Link"), ",")); len(m) > 0 {
			path = m[1]
		}
	}
	return nil
}
func validRepo(name string) bool {
	if !repoPattern.MatchString(name) {
		return false
	}
	for _, p := range strings.Split(name, "/") {
		if p == "." || p == ".." {
			return false
		}
	}
	return true
}
func repoPath(repo string) string {
	p := strings.Split(repo, "/")
	return "/repos/" + url.PathEscape(p[0]) + "/" + url.PathEscape(p[1])
}
func (g *github) account(ctx context.Context) (string, error) {
	var x struct {
		Login string `json:"login"`
	}
	_, err := g.request(ctx, http.MethodGet, "/user", &x)
	if err == nil && x.Login == "" {
		err = fmt.Errorf("missing GitHub account")
	}
	return x.Login, err
}
func (g *github) repositories(ctx context.Context, scope scanScope, consume func(json.RawMessage) error) error {
	const sorting = "&sort=full_name&direction=asc&per_page=100"
	switch scope.Kind {
	case "organization":
		if !orgPattern.MatchString(scope.Owner) {
			return fmt.Errorf("invalid organization name")
		}
		return g.pages(ctx, "/orgs/"+url.PathEscape(scope.Owner)+"/repos?type=private"+sorting, "", consume)
	case "personal":
		return g.pages(ctx, "/user/repos?visibility=private&affiliation=owner"+sorting, "", consume)
	default:
		return fmt.Errorf("an explicit scan scope is required")
	}
}
func (g *github) artifacts(ctx context.Context, repo string, consume func(json.RawMessage) error) error {
	return g.pages(ctx, repoPath(repo)+"/actions/artifacts?per_page=100", "artifacts", consume)
}
func (g *github) delete(ctx context.Context, a artifact) error {
	_, err := g.request(ctx, http.MethodDelete, repoPath(a.Repo)+"/actions/artifacts/"+a.ID, nil)
	return err
}
func (g *github) run(ctx context.Context, a artifact) (json.RawMessage, error) {
	var out json.RawMessage
	_, err := g.request(ctx, http.MethodGet, repoPath(a.Repo)+"/actions/runs/"+a.RunID, &out)
	return out, err
}
