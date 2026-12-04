# Scan a checkout

```sh
doomer scan quick --list-categories
doomer scan quick ../project --category pqc --screen-only
doomer scan quick ../project --category pqc --scope tree --format prompt > pqc-review.md
doomer scan quick ../project --category pqc --scope tree --format cyclonedx > cbom.json
doomer scan quick ../project --category pqc --scope tree --explain --model MODEL
doomer scan quick --category pqc --base origin/main --head HEAD
doomer scan deep --list-adversaries
doomer scan deep --scope tree --adversary security/post-quantum-readiness
```

Both commands accept a path inside a Git checkout. With `--scope auto`, a dirty
checkout is compared with `HEAD`. The target is the current working copy,
including staged and unstaged edits and non-ignored untracked files. A clean
checkout scans the whole eligible tree. `--base` selects diff scope. Use
`--scope tree` for the whole working copy, or add `--head REF` to select a
committed tree. In diff scope, `--head REF` excludes uncommitted edits.
All refs are local. Scan does not fetch or check out refs.

Repeat `--include` to select repository-relative path globs. The globs
apply to both scan evidence and uploaded source. Git ignores and the checkout's
root `.doomerignore` still apply. Use `--verbose` to show skipped paths in text
output. JSON reports always include any known skipped paths along with the scope,
target, tree fingerprint, and screening status.

Quick uses the built-in rules on the selected Doomer service. Repeat
`--category` to select a subset. `--screen-only` sends the selected diff or uploads the selected tree through
the workspace snapshot upload. Doomer runs the rules and returns unassessed
candidates. Select only `--category pqc` for SaaS SubQ assessment. It uses
stored rule evidence and returns classical-only, hybrid/PQC, false-positive, or
uncertain decisions. `--format prompt` writes a copyable prompt with the
assessed leads and source anchors. The prompt leaves source reading to the
recipient and requires no local model or API key. `--explain` uses those same
SubQ decisions and sends bounded excerpts from the captured source to your
configured model, including nearby candidate call sites in the same file and
on the same side of a change. It groups the results by use, such as JWT signing
and verification or private-key handling, across all explanation batches. Text
shows every distinct location and one example with its risk per group. JSON and prompt
output retain every lead, its explanation, and its group. A group can include
multiple issuers, consumers, or trust boundaries. The provider must support
streaming chat completions. Each explanation batch waits up to 90 seconds
without model output. Reasoning and answer chunks reset that timer, and
Ctrl-C cancels the scan. PQC results omit fix recommendations. For other category selections, full Quick sends bounded excerpts to the selected model, allows read-only searches
of the captured source, and submits the resulting hypotheses with the source
to the configured Doomer service for scoring. It requires `--model` or
`DOOMER_SCAN_MODEL`. The default `openai` provider uses `OPENAI_API_KEY`.
For `--provider openai-compatible`, configure `DOOMER_SCAN_BASE_URL` and
`DOOMER_SCAN_API_KEY`. `DOOMER_SCAN_PROVIDER` can select the default provider.

For whole-tree scans with only `--category pqc`, supported Doomer services
save complete results with the uploaded snapshot. A new snapshot reuses
results for paths with unchanged content and scans changed files in full.
Deleted or excluded files drop out of the report. With `--explain`, Doomer
also saves the generated explanation text and reuses it for unchanged
evidence with the same prompt, provider, and model. Provider credentials stay
in the CLI. Use `--scope tree --force` to refresh screening, SubQ decisions,
and any requested explanations while reusing uploaded file contents.

## Export a CycloneDX CBOM

Use `--format cyclonedx` with only `--category pqc` and whole-tree scope.
The command writes a CycloneDX 1.6 JSON inventory to stdout and sends progress
to stderr. It works with SubQ alone. Pass `--screen-only` for unassessed matches
or `--explain` to enrich usage labels with your configured model.

Metadata records the Doomer version, source commit when available, snapshot
fingerprint, scan status and scope, and the exclusion policies and available
counts. For a working copy, the commit identifies its HEAD and the fingerprint
identifies the selected working tree. Each recognized algorithm retains its
assessment and repository-relative source locations where available. Unidentified
leads retain their assessment and available locations in metadata. The export
omits source excerpts, raw matches, explanation text, credentials, key material,
and excluded filenames.

The CBOM marks the inventory incomplete because PQC Quick screens for a
limited set of public-key patterns. Check the screening status and file counts
to distinguish a finished scan from a truncated one. If a scan fails after
capturing the tree, it emits a CBOM with available results and exits nonzero.
Repository-relative source locations can still reveal project structure.

After a whole-tree PQC `--explain` run, use the same checkout, Doomer service,
and profile to read one group at a time:

```sh
doomer scan next
doomer scan next --format json
```

Each call shows the next group with findings you haven't seen. A rescan keeps
your progress for findings that are still present, even if their lines move or
other findings in the group disappear. When a group gains findings, `scan next`
shows the new ones. Use `--after ''` to start again or `--format prompt` to
hand one group's evidence to another model.
Reading a saved scan does not upload source or call a model. If you ran the
scan before support for checkout progress, repeat its original command once
to associate the saved report with the checkout using any cached explanations.

Deep requires a Doomer login. With no `--adversary`, it runs the configured
review composition. Repeat `--adversary` to request named catalog packages.
A tag or SHA-256 digest can identify an exact release in the configured registry.
The selected Doomer service must support the scan protocol for either hosted
mode. Missing service support, model failures, and exceeded assessment budgets
produce an error. Use the scope flags to narrow large scans.
