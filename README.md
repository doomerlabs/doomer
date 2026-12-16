# Doomer CLI

<!-- Temporary watch test; safe to remove. -->

A Cobra/Viper client for the Doomer SaaS. It supports connection
profiles, login, logout, packaging and publishing private adversaries, and submitting
Git worktrees for hosted review with `doomer review`. Local `run` execution is not implemented.

## Build

Requires Go 1.26.9 or newer.

The Nix development shell supplies Go 1.26.9, Node 22, and the build and CI
tools. With Nix and direnv installed, run `direnv allow` in this checkout to
activate it. You can also enter the shell with `nix develop`.

```sh
make build
./bin/doomer --help
```

## Doomer Test

Use `doomer test --help` to record and serve backend dependencies, inject failures,
and check for upstream changes. See [Service doubles and the v1 format](docs/test.md).

## Coding-agent onboarding

Use the Node manager for installation, updates, consent and agent hooks:

```sh
npx @doomerlabs/doomer@beta install
npx @doomerlabs/doomer@beta doctor --json
```

After setup, open `/hooks` in each selected agent to review and trust Doomer.
Start a new session if the hooks have not loaded, then give the agent a small
coding task. Doomer reviews it automatically; a completed review confirms
activation. Installation alone does not prove that hooks are running.

Selecting Codex installs hooks in the active home and other initialized Codex
homes detected on that machine. These include the default home, named
`~/.codex-*` and `~/.codex_*` homes, Codex Accounts profiles and Doomer
Developer desktop profiles. Named TOML profiles in one home share its hooks.
Run setup again after creating another profile. For a custom location, run it
with that `CODEX_HOME`. A remote install cannot populate a local desktop's
Hooks panel. Check hook trust and any reviewer policy in each affected home.

Upload consent, hook trust and Codex approval are separate. The installer can
propose a scoped reviewer rule when the host supports it. On Codex versions
where a local policy replaces the entire default policy, Doomer appends its
rule to your existing full policy. If you use the defaults, it can offer to
copy the verified default rules from this profile’s Codex catalog first.
A local copy stops receiving automatic updates to those rules. Review this
choice before allowing it. Doomer preserves managed rules and saved declines.
The full policy proposal includes `watch add DIRECTORY --control KEY` for
one approved checkout during the active turn. It excludes persistent
registration. Existing users can review the updated proposal during
`update` or `onboard`. The host can still deny a review.

Use `npx @doomerlabs/doomer@beta doctor` for a readable diagnosis. Structured output
includes repair actions in `issues`, plus `uploadApproved` and `activation`.
Missing upload approval is reported separately from installed configuration;
declining it keeps automatic uploads off. Follow the reported command for
missing files or hooks, or the settings-file instruction for disabled hooks.

Hooks are required for automatic reviews. The user must grant upload permission
and trust the hooks through the agent's native controls. Direct CLI reviews and
adversary publishing also work with a standalone CLI installed through Homebrew;
they do not require a skill or Node-managed hooks.

`doomer help` lists the public workflow. `doomer review`, `doomer finding`, and
`doomer adversary` provide their own help and examples. Legacy `prepare`, `task`,
and `preflight` entry points remain hidden compatibility commands for the older
pinned `doomer-review` installation; they are not part of the new workflow.

## CLI maintenance and advisories

`doomer upgrade --check` checks without installing. `doomer upgrade` updates only
the CLI: Homebrew installations delegate to `brew upgrade doomer`; Node-managed
installations delegate to the installed manager's CLI-only `upgrade`; standalone
stable binaries verify the signed catalog and archive before atomic replacement.
Development binaries and legacy pinned runtimes are never silently replaced.

Use `doomer status` for local installation information, `doomer notices` for current
service advisories, and `doomer support bundle` for a private local diagnostic
bundle. Sending a bundle requires explicit `--upload`. JSON is available with
`--json` on status, upgrade and notices.

The direct watcher carries server advisories in `watch results` and `watch findings ls`. An agent must display a pending notice to the user and execute its
exact acknowledgement command. Reading the notice or returning a report never
counts as delivery. The Stop hook keeps the watcher available while delivery is
pending; interruption still cancels it. Notice acknowledgement is local and tied
to the exact advisory revision. Advisories do not authorize software updates.

## Watch repositories while you code

For the Node-managed integration, `doomer watch` reviews settled source changes,
including manual edits, without pre/post-tool attribution. The prompt hook starts
watch; before answering, the agent runs `doomer watch results` to wait for Quick
results. If there are findings, the agent retrieves them with
`doomer watch findings ls` and records each decision using
`doomer watch findings respond`. The prompt
hook supplies these commands through additional model context. Decisions are
sent to the existing workspace review feedback API as `fixed`, `dismissed`, or
`deferred`, with agreement and a reason. An unanswered finding stays unanswered
until the service confirms the response was saved.

Automatic Quick review is best effort. If the service times out or takes longer
than the watcher can wait, `watch results` returns `quick_timed_out: true` and
`complete: false`. When no other work remains, `next_action: continue_task`
ends review handling for the turn. The agent skips the timeout message and
Stop stays silent even if a finding arrives later. A timeout leaves the review
undecided. Other repositories, service advisories and PR reviews are independent.

Each turn starts with a baseline of existing changes. Codex Quick watches
the containing checkout or the plain working directory. The PreToolUse hook
registers other checkouts when an edit names a file or a recognized shell write
target, including inside a nested worktree. Independent turns can review
different checkouts in a shared workspace. Edits made concurrently in the
same checkout can still appear in the same review.

Before an indirect script edits another checkout, register that specific
checkout using the current turn's control key. Other agents and standalone
watch still discover nested repositories automatically.

```sh
doomer watch add /absolute/path/to/repository --control CONTROL_KEY
```

Wait for registration to succeed before editing. Adding a repository does not
start a review, and adding it again preserves pending changes. Existing upload
permissions still apply. Registration affects only this request's watcher and
lasts until it stops; other concurrent sessions are unaffected.

After recording decisions, the agent runs `watch results` again to check any
resulting edits. The command returns counts, fixes, deferred concerns, and the
latest review link for each repository without stopping watch. Codex Quick
reuses the last completed review only in that turn and checkout when both
the full target tree and latest edit diff are unchanged. A checkpoint after
a revert clears that result. Each new turn starts with an empty review history.
Triage can send the diff and task context under the saved upload grant.
Full repository preparation waits for an accepted assessment.

If Codex denies a review command, end review handling and mention the gap in
the task answer. Stop closes the turn's watcher without reopening the answer
or replaying findings. It cancels unanswered assessment requests immediately.
Already submitted work has up to two seconds to settle after the hook replies.
An unanswered finding can produce a nonblocking warning. A separate blocking service
advisory may request one follow-up after a completed review.
Runtime state stays in memory; feedback is stored with the review in Doomer.

The CLI uses the same workspace review API as the Mac app. Without a login,
it runs free Look Closer reviews with no account needed and returns an unlisted review link.
A signed-in profile can also run Deep review. The Mac app is not required.

```sh
make build
./bin/doomer login                  # optional: enables authenticated reviews
./bin/doomer watch
```

For automatic agent reviews, use the Node installer described above. The fixed
hook command is `doomer watch agent`; the agent supplies its session and working
directory. For a manually managed foreground watch, run `doomer watch DIRECTORY`
after approving uploads through the installer.

The public `watch start`, `watch stop`, and `watch ls` commands have been removed.
The installed hooks start and finish each request's watcher. A standalone
`doomer watch /path/to/workspace` stays in the foreground until interrupted.
It discovers nested repositories and reviews later settled file changes,
including manual changes, without submitting anything simply because it started.

The nearest `.doomer.env` can select `DOOMER_API_URL`, `DOOMER_CONFIG_DIR`,
`DOOMER_TOKEN`, and `DOOMER_PROFILE`. Explicit flags take precedence, followed by
directory settings, inherited environment, and saved defaults. Values are literal
assignments; Doomer never executes the file as shell code.

Use the current hook's control key when adding an outside repository:

```sh
doomer watch add /path/to/another-repo --control CONTROL_KEY
doomer watch results --control CONTROL_KEY
doomer watch findings ls --control CONTROL_KEY
doomer watch findings respond --control CONTROL_KEY --input-file /path/to/decisions.json
```

Repeated registration preserves the baseline and pending reviews. Registration
lasts only for that running watcher. Existing upload permission remains required.
The older `watch add` without `--control`, `watch rm`, `watch status`, and
`watch uninstall` operate on legacy persistent configuration, not this request's
watcher; they should not be used to manage request-scoped directories.

For a legacy installation already paused by an older CLI, `doomer onboard
--resume` is the explicit recovery path. Ordinary onboarding and automatic hooks
never clear that pause. Existing installed `watch agent-hook` commands remain
accepted as an alias so a CLI-only update does not break trusted hooks; newly
installed hooks use `watch agent`.

## Finding evidence

List project findings, then use an ID from the list or a Doomer PR comment to retrieve its full evidence as markdown:

```sh
doomer finding ls --project my-project
doomer finding get a1b2c3d --project my-project
doomer --profile work finding get <finding-id>
```

`ls` shows the newest 50 stored findings. Use `--limit` (1–200) and `--offset` to page through older findings.

This uses the selected profile's existing login and API endpoint. Short IDs are
unique within a project and use `--project` or the profile's selected default
project. The server checks your current access. Full IDs from older comments
remain supported without a project selector. Both forms work whether the team
allows secret links or requires CLI-only access, including retained evidence
after a PR closes.

The SaaS must support the finding-detail endpoint and enable the project's
`review_finding_details` feature flag. A missing finding, unavailable project
access, or disabled flag returns an error without printing private response data.
This command reads evidence only; it does not modify code or GitHub comments.

## Profiles

```sh
doomer profile add work --endpoint https://doomer.ai/api
doomer profile use work
doomer profile ls
doomer --profile work login
doomer --profile work logout
doomer profile rename work company
doomer profile rm company
```

The default profile is `default`. A profile can also be used directly with
`--profile NAME` without saving settings first. Tokens are isolated by both
profile name and API service. Profile names are case insensitive and accept
letters, digits, hyphens, and underscores.

Connection precedence is `--api-url`, `DOOMER_API_URL`, top-level `api-url` in
settings, the selected profile's endpoint, then
`https://doomer.ai/api`. `DOOMER_REGISTRY_HOST` overrides the registry host
stored with login credentials (default: `registry.doomer.ai`).
Profile selection is `--profile`, `DOOMER_PROFILE`,
the saved selected profile, then `default`.

Renaming a profile preserves its endpoint and credentials and updates the saved
selection. Removing a profile deletes its local credentials for every endpoint
without revoking tokens remotely. Removing the selected profile selects
`default`. The implicit `default` profile remains available after removal.

Settings live in `settings.yaml` and credentials in `config.json` under the
platform's user configuration directory for `doomer`. `DOOMER_CONFIG_DIR`
overrides that directory for isolated installations or tests. Settings never
contain tokens. The credential format and platform path are compatible with
previous installations; the legacy `~/.adversary/config.json` fallback is
retained when using the default directory.

Profiles separate accounts and API connections, including multiple accounts on
the same service. Login authenticates the selected account without choosing a
project. Each profile can select a default project for its API endpoint with
`doomer project use <slug>`. An explicit `--project` overrides that selection.

## Projects

```sh
doomer project ls
doomer --profile work project ls
doomer project use my-team
```

Lists the selected account's projects with `SLUG` and `NAME` columns, sorted by
slug, with `*` beside the selected default. `project list` is an alias.
When the account has only one project and no saved selection, that project is
used automatically. With multiple projects, select one with `project use`.
Service-account and CI tokens list their scoped project. Logging out clears the
selected project for that login; other profiles and endpoints are unchanged.

## Authentication

`doomer login` uses device authorization by default: open the service's displayed
URL in your browser while the CLI waits for approval. This works locally, over
SSH, and in browser terminals without a loopback callback or environment detection.
Use `--device=false` to explicitly use a local browser callback. Password and
token login modes are unchanged.

```sh
# Login from any terminal
doomer --profile work login --name "My laptop"

# Headless device login or short-lived automation login
doomer --profile work login --device
doomer --profile work login --ci

# Password login (otherwise prompts with hidden terminal input)
printf '%s\n' "$DOOMER_PASSWORD" | doomer --profile work login \
  --email-address user@example.com --password-stdin

# Import an existing service-account or CI token
printf '%s\n' "$DOOMER_TOKEN" | doomer --profile work login --token-stdin

# Revoke remotely, then remove local credentials
doomer --profile work logout

# Remove credentials without contacting the SaaS
doomer --profile work logout --local-only
```

`--registry-namespace` remains accepted with `--token-stdin` for compatibility.
If the selected profile already has an unexpired login, `login` creates and
selects a new profile (for example, `default-2`) and preserves the existing
credentials. The new profile keeps the same API endpoint. Use `login --replace`
to deliberately replace the selected login, or `--profile NAME login` to use a
named profile. Expired logins are refreshed in place. Failed authentication does
not create or select a profile.
If revocation fails, logout preserves local credentials for retry. Credential
writes are atomic, locked, and restricted to the current user on Unix. Logout
uses compare-and-swap to avoid deleting a concurrently replaced token. API
endpoints require HTTPS, with loopback HTTP allowed for development.

## Review your worktree

```sh
# Review the repository containing the current directory:
doomer review

# Select a profile and another worktree:
doomer --profile dev review --path ../feature-worktree

# Choose a baseline explicitly:
doomer review --base origin/main --format json
```

There is no project selector for `review`. SaaS uses the repository's Git remote
to find a unique project accessible to the logged-in account. With no match or
multiple matches, account-level settings apply. A saved project is ignored for
reviews; other commands retain their project selection.
`--path` defaults to the current directory; a subdirectory selects its entire
repository. The command uploads immutable snapshots using the selected profile.
Look Closer uses a score threshold of 80/100 by default. Lower it to return more
tentative areas to investigate; it does not change deep-review filtering:

```sh
doomer review --look-closer-threshold=55
```

By default it runs both reviews: it returns Look Closer results synchronously,
with a link to the deep review continuing on the server. It reuses the same
content-addressed upload cache as `watch` and needs no installed agent hooks.

```sh
# Look Closer only; do not run a deep review:
doomer review --deep-review=false

# Deep review only:
doomer review --look-closer=false
```

All modes use the workspace API and the same user/service-account credentials
as `watch`.

The summary always shows changed files, added/deleted lines, and hunk counts.
Add `--show-diff` to print the exact patch before uploading and running the review:

```sh
doomer review --base origin/main --path ../my-repo --show-diff
```

It defaults to false. The patch goes to stderr so `--format=json` keeps stdout
machine-readable. Non-ignored untracked files are included in the patch.

Enable reviews separately from choosing which results to wait for:

| Look Closer | Deep review | Command |
|---|---|---|
| Sync | Async | `doomer review` (default) |
| Async | Async | `doomer review --wait=none` |
| Async | Sync | `doomer review --wait=deep` |
| Sync | Sync | `doomer review --wait=all` |
| Sync | Disabled | `doomer review --deep-review=false` |
| Async | Disabled | `doomer review --deep-review=false --wait=none` |
| Disabled | Async | `doomer review --look-closer=false` |
| Disabled | Sync | `doomer review --look-closer=false --wait=deep` |

`--wait=look-closer` explicitly selects the default wait behavior. Bare `--wait`
means `--wait=all`, waiting for all enabled stages. Disabling both reviews or
explicitly waiting for a disabled stage is an error. Async commands still wait
for upload and server acceptance; the reviews then run on the server.

To wait for the review and print its results:

```sh
doomer review --wait
doomer review --wait --timeout 20m --poll-interval 5s --format json
```

Waiting starts after the upload is accepted. Look Closer has a 30-second default
wait; Waiting for the deep review raises the default to 30 minutes.
Both poll once per second. `--timeout` and `--poll-interval` override these defaults. Output includes the last known status even on a
wait failure. A failed, cancelled, or expired job, a timeout, or a polling error
exits nonzero. A completed review exits zero regardless of its conclusion or
finding count; workflows can inspect the JSON result for their own policies.
Cancelling the wait does not cancel the hosted job. The review ID remains usable
with `review get --workspace`, so a timeout never requires submitting another review.

Read that submission's status and results with:

```sh
doomer review get <review-id> --workspace
doomer review get <review-id> --workspace --format json
```

`review status <review-id>` is an alias. Omit `--workspace` only when reading
a legacy submission. The response includes the job status,
summary, conclusion, complete findings, and any job error when available. A queued
or running review may not have results yet. Reading a failed job still exits
successfully if the lookup succeeds; inspect `data.status` and `data.error` in
JSON output. Access uses the selected profile and the submission's ownership.
`finding ls` continues to list stored findings across a project; use `review get`
for the findings belonging to a specific CLI worktree review.


The default baseline is the merge base of HEAD and origin's local default-branch
ref, falling back to origin/main, origin/master, main, master, then HEAD. No refs
are fetched. `--base` uses the specified local ref or commit directly. If the baseline and worktree have no eligible changes, the CLI exits without submitting a review. Both clean feature branches and uncommitted work are supported.

Snapshots include tracked files and non-ignored untracked files, with current
working bytes taking precedence over the index. Manual and hook-triggered
reviews apply the same exclusions:

- Git ignore rules apply to untracked files and directories. Git still tracks
  a file if you add its name to `.gitignore` later.
- A root `.doomerignore` applies to tracked and untracked paths in the worktree
  and baseline. It uses Git's ignore syntax, including globs, leading `/` for
  root-relative patterns, directory patterns and `!` negation. To re-include a
  file inside a directory, keep its parent directories eligible. Negation only
  affects `.doomerignore` rules.
- A path is excluded from both trees if either version contains a NUL byte,
  contains invalid UTF-8, or is larger than 1 MiB (1,048,576 bytes). Set
  `DOOMER_REVIEW_MAX_FILE_BYTES` in the CLI or hook process environment to an
  integer from 1 through 20,971,520 to override the default.

For example, an iOS repository can add:

```gitignore
/DerivedData/
**/*.xcuserstate
/Generated/*
!/Generated/README.md
```

Run `doomer review --show-skipped` to list excluded paths and reasons on stderr.
The list can include unchanged paths and directory summaries for Git-ignored
content. Exclusions are intentional. If every change is excluded, the CLI
reports “No eligible changes to review.” Coverage is incomplete only if an
eligible change could not be assessed.

Captures skip symlinks and Git metadata. No commits, index changes, builds,
hooks, or filters are run during capture. The upload path supports 1 GiB of
eligible source and at most 20,000 eligible files per tree. Submodules, sparse
checkouts, unresolved merges and eligible Git LFS pointers cause an explicit error.

SaaS stores repository identity, branch, HEAD SHA, and dirty status alongside verified
baseline and target tree fingerprints. Fingerprints cover every captured path,
file mode, and file's exact bytes, independent of branch names and commits.
Hashing shares the upload capture pass and batches baseline Git object reads.
The same dirty code gets the same target fingerprint after it is committed,
provided the paths, bytes, and executable modes are unchanged. Line-ending or
Git-filter transformations can change that identity. Git metadata is informational;
SaaS recomputes the tree fingerprints from the validated upload.

Repeating the exact capture resumes the same submission, including after a lost
upload/finalize response. The fingerprints remain after snapshot payload cleanup.
Automatic matching or reuse when a PR opens is future work; this change stores
the identities needed for it. See [the fingerprint contract](docs/review-snapshots.md).
The SaaS schema update must be applied through its normal SchemaHero workflow
before using the new CLI review submission metadata.

## Private adversaries

Publish an adversary project containing `adversary.yaml` and its runtime files:

```sh
doomer --profile work login
doomer adversary init my-reviewer
cd my-reviewer
npm ci
npm test
cd ..
doomer adversary pack ./my-reviewer --check
doomer adversary pack ./my-reviewer
doomer --profile work adversary push my-reviewer:1.0.0
# On another machine, use your team's namespace:
doomer --profile work adversary pull my-team/my-reviewer:1.0.0
```

Use the name and version printed by `pack` as the local reference. The default
push destination is `registry.doomer.ai/<team-namespace>/<name>:<version>`.
The CLI uses the selected profile's namespace or retrieves it from your account.
`DOOMER_REGISTRY_NAMESPACE` overrides that namespace. For imported service
account tokens, supply `login --token-stdin --registry-namespace my-team`.

The CLI uploads the package image and layers. SaaS processes hosted uploads:
it extracts `adversary.yaml`, `README.md`, and `CHECKS.md` from the package,
publishes versioned OCI attachments, and signs private team packages. Downloads
verify and cache publisher signatures when available. Hosted processing can
finish after `push` returns; `push` reports the immutable upload digest.
External registries receive the package image and layers without SaaS processing.

```sh
# Override the destination or use Docker credentials for an external registry:
doomer adversary push my-reviewer:1.0.0 ghcr.io/my-team/my-reviewer:1.0.0
doomer adversary pull ghcr.io/my-team/my-reviewer:1.0.0

# Inspect and maintain local packages:
doomer adversary ls
doomer adversary inspect my-reviewer:1.0.0
doomer adversary check
doomer adversary rm my-team/my-reviewer:1.0.0
```

`adversary ls` lists every local reference, including tags pointing to the same
package. `adversary rm` removes one local reference; it leaves remote packages
and shared local content intact. Use `--if-digest sha256:...` when a script needs
to remove a reference only if it still points to an expected digest. Ambiguous
short names require a fully qualified reference from `adversary ls`.

`pack --check` validates the manifest and inventories files without building or
writing artifacts. `pack` runs the project's build script; it supports
`--builder local` (default, npm and Node 22) or `--builder docker`.
`--name` overrides the local artifact name. `pack`, `push`, and `pull` support
`--format json`; the deprecated `--json` alias is retained for compatibility.
Build logs and transfer progress are written to stderr.

Manifests may declare `requires: [go-module-dependencies]`. The CLI validates
and preserves this field when packaging; the hosted review runtime prepares
the dependencies. Packing does not run that prerequisite or download the
reviewed repository's Go modules. Unknown or duplicate prerequisite names are
rejected. Publish such packages only after the hosted runtime supports them.

`DOOMER_DATA_DIR` overrides artifact storage. The store uses the previous CLI's
platform data directory and `repository-v1` format, so existing packages remain
available. References support tags and immutable digests. Loopback registries
use HTTP for local development; remote registries use HTTPS.

## Development

```sh
go test -race ./...
go vet ./...
```

Authentication and credential-storage code has been adapted from the previous
CLI, together with its package builder, OCI registry client, and artifact store.
This repository contains no local review engine or prior release artifacts.

## Releases and Homebrew

Depot CI reads `.depot/workflows/ci.yml` and `.depot/workflows/release.yml`.
Push an immutable CalVer tag such as `2026.10.3` from reviewed `main` to build
and publish a release. Depot also opens the verified Homebrew formula PR and
waits for automatic review/merge into `doomerlabs/homebrew-tap` as `doomer`.
Install with `brew install doomerlabs/tap/doomer`.
Prerelease tags such as `2026.10.3-beta.1` update `doomer-beta` separately.

Release archives include stamped version/commit/build metadata, checksums,
an SPDX dependency graph, and a release manifest. `doomer version` and
`doomer --version` print build metadata. Unstamped builds report version `dev`.
See [release operations](docs/release.md) for the publication and secret setup.

Environment variables use the `DOOMER_` prefix. Legacy `ADVERSARY_*`
variables are ignored, including API and registry overrides. This SaaS bridge
has no local model/provider or Node runtime configuration. `DOOMER_DATA_DIR`
overrides the artifact data directory; credentials remain in the separate
configuration directory.

### No account needed

No login is required for `review` or `watch`. Direct `review` invocation authorizes sending
source code and review context to the selected service. Runs without an account always use
Look Closer only, even when Deep review is requested. By default the CLI waits for
Look Closer; `--wait=none` still returns immediately. Existing signed-in profiles
keep their normal review modes.

The unlisted link lets anyone holding it view that one review. It can be saved to
an account after signing in. Unclaimed links expire after seven days. To run Deep
review, log in and rerun the review. Login does not silently merge anonymous
uploads into the account.

Anonymous identities, uploads and hooks are isolated by API URL and profile.
To test locally without changing your existing login:

```sh
./bin/doomer --profile anonymous-local --api-url http://localhost:3000/api review --path /path/to/repo
./bin/doomer --profile anonymous-local --api-url http://localhost:3000/api watch /path/to/repo
```

Codex still manages hook trust in `/hooks`. Agent feedback keeps using the same
conversation-scoped workflow. Hooks stay quiet when no useful results are ready;
the CLI displays the review link even when Look Closer returns no areas.

### Check your account

```sh
doomer whoami
doomer whoami --profile anonymous-local
doomer whoami --profile work --format json
```

`whoami` shows the profile and service, and verifies a saved login with that
service before showing account, team and plan information. With no login it
reports no-account mode. It does not create credentials or change profiles.
An expired or rejected login is reported as an error, not as anonymous mode.

### Reuse content across profiles

When the service supports it, the CLI answers a fresh challenge using the entire
local file before reusing content uploaded by another identity. A SHA alone never
grants access. Successful proofs avoid sending the file again; unavailable or
rejected proofs fall back to normal upload. This works for uncommitted changes
and private repositories as well as public code.

`watch` reports the bytes and blobs reused after proving possession. This saves
upload bandwidth; it still reads local files to calculate the proof. Reuse can
reveal that identical content is already stored, but not who uploaded it.

Uploads show preparation and reuse checks, followed by byte progress for each
batch of required content. Progress includes bytes sent, percentage and an
estimated remaining transfer time. Waiting for server confirmation is shown
separately; upload estimates do not include the review itself. Human progress
messages go to stderr for `review`, so `--format json` keeps stdout readable by
other programs.

### Installation and permission readiness

For the new Node-managed workflow, run `npx @doomerlabs/doomer@beta doctor --json`.
It reads installation and permission state without granting access. Hooks require
explicit upload approval and native agent trust. The old `preflight` command is
retained only for legacy `doomer-review` installations.

### Support diagnostics

Run `doomer support bundle` from the affected checkout to save a private JSON diagnostic
report. Add `--upload` only when you want to send it to Doomer support. Python is not required.

```sh
doomer support bundle --upload --name "Pat" --email pat@example.com --tag case=123
doomer support bundle --repo /path/to/checkout --output ./diagnostics.json
```

The report includes installed binary versions, skill hashes, hook command shape,
watcher state, recent hook metadata, Git status counts and review correlation IDs.
Home and checkout paths are redacted. Repository and branch names, installation,
session and review IDs remain visible. Source files, diffs, changed filenames,
raw logs, raw hook commands and credential files are excluded.

Uploads use the selected API/profile and are private to support administrators.
An authenticated account is identified by the server. Anonymous uploads use a
hashed anonymous identity, and optional name/email/tags are self-reported.
Local inspection is the default; uploading requires `--upload`. A local report remains available when an
upload fails, and `--output` refuses to overwrite an existing file.

### Reset legacy onboarding

For Node-managed installations use `npx @doomerlabs/doomer@beta uninstall` or `revoke`.
The following reset command is for older managed installations only.

Run `doomer onboard reset --dry-run` to discover installed integrations and preview
cleanup. Run `doomer onboard reset` to apply it; `--json` provides the same report
for scripts. No repository argument is required.

Reset discovers Codex and Claude in their standard home directories, side-by-side
`.codex-*` / `.claude-*` directories (and underscore variants), `CODEX_HOME` / `CLAUDE_CONFIG_DIR`, and Codex
Accounts profile homes. It covers all profiles in discovered Doomer state roots
(including `DOOMER_CONFIG_DIR`) and repositories recorded by those profiles.
It stops discovered watchers, pauses managed tasks, removes Doomer hooks and
associated Codex hook trust, removes recognized Doomer reviewer policy and
instructions, and revokes upload, portable, and software-update approvals.
Pending onboarding and hook activation state are cleared. Login credentials,
review history, installed CLI binaries, and unrelated agent settings are kept.

The report lists each discovered installation, path, planned cleanup, and result.
Unknown custom skills/policy, symlinks, inaccessible files, and unsupported layouts
are reported for manual cleanup with a nonzero exit status. Arbitrary custom
homes that are neither in the known locations nor environment overrides cannot
be discovered automatically. Reset does not change organization-managed policy
or delete data already uploaded to Doomer. Restart running coding agents to unload
cached hooks/policy, then onboard again to grant access.

Approvals timestamped at or before a reset are invalidated. An unreadable or
corrupt reset record blocks permission reuse until repaired; it never restores
an old approval by ignoring the reset.
