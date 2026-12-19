# GitHub Artifact Manager

Single-binary Go application for inspecting and selectively deleting GitHub Actions artifacts in private repositories. The HTML, CSS and JavaScript are embedded using `go:embed`. No runtime Python, Node.js, GitHub CLI, database or extra assets are required. A browser and internet access to GitHub are required.

## Run

Windows PowerShell:

```powershell
.\GitHubArtifactManager-2.1.1-windows-amd64.exe --org "my-organization"
```

Linux / macOS (choose the correct OS and architecture binary):

```sh
chmod +x GitHubArtifactManager-2.1.1-linux-amd64
./GitHubArtifactManager-2.1.1-linux-amd64 --org my-organization
```

`--org` is optional and only prefills the organization login; it never starts a scan. The application opens a browser on a randomly selected loopback port. Use `--no-browser` to print the local URL without opening it, `--port 8080` to choose a fixed loopback port, or `--version` to display the version. Stop with Ctrl+C. Run only on a trusted local machine; the local web UI is not a multi-user authentication boundary.

## Authentication

Create a fine-grained personal access token at https://github.com/settings/personal-access-tokens/new. Select the target organization as resource owner, the repositories you wish to manage, Metadata read access, and Actions read/write access. Organization token approval and SSO policy may apply. Classic tokens with `repo` scope can also work, but fine-grained tokens reduce exposure. Paste the token into the application or provide `GH_TOKEN` (preferred) or `GITHUB_TOKEN` as a process environment variable. The token is held in memory; the application does not persist it or send it to the browser. The browser's own password manager or external process environment may store credentials independently. An environment variable remains in the parent shell until removed. Use Disconnect to clear application credentials and inventory.

### Reuse an existing GitHub CLI login (optional)

If you have authenticated using `gh auth login --hostname github.com`, select **Use GitHub CLI login** in the application, or launch it with `--gh`:

```powershell
.\GitHubArtifactManager-2.1.1-windows-amd64.exe --gh --org "my-organization"
```

This invokes `gh auth token --hostname github.com` without token environment overrides, captures its output in memory and validates it using the GitHub `/user` endpoint. GitHub CLI is optional; no CLI is required when you paste a personal token or set an environment variable. The app does not automatically scan after any authentication method.

To pass the CLI's current token (including environment overrides if present) via PowerShell instead:

```powershell
$env:GH_TOKEN = (gh auth token --hostname github.com).Trim()
.\GitHubArtifactManager-2.1.1-windows-amd64.exe --org "my-organization"
Remove-Item Env:GH_TOKEN -ErrorAction SilentlyContinue
```

Launch from the same PowerShell session to inherit its environment. Do not put credentials in command-line flags, logs or chat. Authentication failures remain visible in the connection panel with HTTP status and a safe diagnostic. A successful `/user` request verifies the account, not organization authorization: organization SSO, OAuth approval, repository permissions and IP restrictions can still affect scans.

## Operation

1. Connect to GitHub.
2. Select Organization (default), enter its GitHub login, and click Scan repositories. Alternatively select My personal repositories. No scan is run on startup or login. No account-wide scan option exists.
3. Review the repository count, reported artifact sizes, scan errors and inventory scope. Search, filter by repository/age/size/status, sort columns and inspect artifacts. Details include artifact ID, raw metadata, size, timestamps, branch, SHA, digest when returned, and optional workflow-run metadata.
4. Select artifacts individually or across the filtered results. The total selected size includes selections outside the current filter. Inspect the confirmation list, then type `DELETE` to permanently delete the selected artifacts. Failed deletions are shown separately. Switching or rescanning scope invalidates prior selections. Changing the requested scope without rescanning disables deletion from the previously scanned scope in the UI.
5. Export the filtered inventory as CSV or rescan to refresh it.

The app scans only accessible **private** repositories, excluding public and internal repositories. It queries `/orgs/{org}/repos?type=private` (organization mode) or `/user/repos?visibility=private&affiliation=owner` (personal mode). It checks owner names again on the server and rejects a private repository from a different owner. Pagination is supported. If an API call fails, the inventory is labeled incomplete. A token may not have visibility into every repository, so a successful scan does not prove complete coverage of the organization. Reported artifact bytes are not billing usage. Deleting artifacts does not remove prior accrued storage charges. It may affect workflow jobs still using them. GitHub Releases, release assets, caches, packages, repository files, workflow runs and logs are not deleted.

## Releases

Pushing a new tag such as `v2.1.2` runs the Go tests and `go vet`, then publishes a GitHub Release with Linux, macOS (`darwin`) and Windows binaries for AMD64 and ARM64, plus `SHA256SUMS`. The workflow uses the tag for the version in filenames, `--version` and the web UI. It drops a leading `v` before a digit and replaces characters outside `A-Z a-z 0-9 . _ + -` with hyphens.

## Build and tests

No third-party Go modules. Source is compatible with Go 1.23+. Release builds use the latest stable Go toolchain.

```sh
go test ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o GitHubArtifactManager .
```

Cross-compile with `GOOS` and `GOARCH` set appropriately, for example `GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o GitHubArtifactManager.exe .`. Windows binaries are not Authenticode-signed; macOS binaries are not Developer ID signed/notarized. Tests exercise mocked GitHub responses, pagination, scope isolation, stale selection protection, exact deletion IDs, rate limiting, and HTTP request protections. Live GitHub credentials and real deletion operations were not used.

GitHub REST API reference (version `2026-03-10`):
- https://docs.github.com/en/rest/repos/repos?apiVersion=2026-03-10#list-organization-repositories
- https://docs.github.com/en/rest/actions/artifacts?apiVersion=2026-03-10
