package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"
)

// Accept a raw credential, a quoted credential, or a copied Authorization value.
// Never log the input or pass a token on the command line.
func normalizeToken(value string) (string, error) {
	value = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "\ufeff"))
	unquote := func(v string) string {
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			return strings.TrimSpace(v[1 : len(v)-1])
		}
		return v
	}
	value = unquote(value)
	if len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
		value = unquote(strings.TrimSpace(value[7:]))
	}
	if value == "" || len(value) > 4096 || strings.IndexFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || r > 127 || r == '"' || r == '\''
	}) >= 0 {
		return "", fmt.Errorf("enter the actual GitHub access token, not a command, assignment or multiline value")
	}
	return value, nil
}

func environmentToken() (string, string) {
	for _, name := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if v := os.Getenv(name); strings.TrimSpace(v) != "" {
			return v, name
		}
	}
	return "", ""
}

// CLI import is opt-in. Ignore token environment overrides so this uses the
// existing stored github.com login. Never expose command stdout or stderr.
func readCLIToken(ctx context.Context) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", fmt.Errorf("GitHub CLI (gh) was not found on PATH; paste a token instead or install gh and restart the app")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "auth", "token", "--hostname", "github.com")
	cmd.Env = cliEnvironment(os.Environ())
	b, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("GitHub CLI credential lookup timed out or was cancelled")
		}
		return "", fmt.Errorf("could not read the GitHub CLI login; run gh auth login --hostname github.com, or paste a token instead")
	}
	return normalizeToken(string(b))
}

func cliEnvironment(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, v := range env {
		key, _, _ := strings.Cut(v, "=")
		switch strings.ToUpper(key) {
		case "GH_TOKEN", "GITHUB_TOKEN", "GH_PROMPT_DISABLED", "GH_DEBUG":
			continue
		}
		out = append(out, v)
	}
	return append(out, "GH_PROMPT_DISABLED=1")
}
