# Service doubles

Use `doomer test` to run local substitutes for backend services. You can exercise them by hand, with Playwright, or from a CI job.

## Run a project scenario

Use a CLI build with `doomer test run`. Start with `doomer test list` and
`doomer test inspect github` to see existing doubles, routes, response counts
and overrides. Both commands support `--json`. Inspect prints recorded paths,
which can contain private values.

For a runnable example, save this as
`.doomer/doubles/github/recordings/repo.yaml` in an empty project.

```yaml
version: doomer.test/v1
request: {method: GET, path: /repo}
responses: [{status: 200, body: {id: 42}}]
```

Create `.doomer/test.yaml` and bind the URL to the variable your client reads.

```yaml
services:
  api:
    double: github
    env: GITHUB_API_URL
scenarios:
  rate-limit:
    services: [api]
    faults:
      api: {failureRate: 1, failureCode: 429}
```

Run both cases with Node 20 or newer. The command after `--` can be your usual
test runner. The assertions below check the responses directly.

```sh
doomer test run -- node -e 'fetch(process.env.GITHUB_API_URL+"/repo").then(r=>require("node:assert").equal(r.status,200))'
doomer test run --scenario rate-limit --report run.json -- node -e 'fetch(process.env.GITHUB_API_URL+"/repo").then(r=>require("node:assert").equal(r.status,429))'
```

- With no scenario, all services run without injected faults. Each invocation
  allocates fresh loopback ports and closes them after the command exits.
  For multiple origins, use `envs: [AUTH_URL, TOKEN_URL, PROFILE_URL]` in the
  recording's origin order. Set `--config PATH` or `--dir PATH` to change
  the project file or doubles directory independently.
- Strict mode requires a successful command, at least one route hit per selected
  service and zero misses. A provider route hit does not prove the login or clone
  succeeded. Assert application behavior in your test. `--strict=false` disables
  the hit and miss requirements. The runner only changes the specified variables.
  Other traffic can still go live. Use isolated credentials and network controls.
- Faults support `failureRate`, `failureCode`, `disconnectRate`, `latency: 250ms`,
  `jitter: 20ms`, `bandwidth` (bytes per second), and `cutAfter` (bytes).
  Use `--seed` for repeatable decisions given the same request order (default 42).
- Pin a service with `sha256` from `test list`. This covers recording and override
  filenames and contents. The private upload version also includes package metadata
  and is a separate digest. Review changes before updating a pin.
- Use a fresh report filename per CI job. The CLI refuses to overwrite files.
  Archive the JSON even when the test fails. It includes the scenario, seed,
  strict setting, outcome, faults, digests and request counts. Report durations
  use nanoseconds. Request bodies, environment values and child logs stay out of
  the report. Setup errors can occur before the report is created.

## Try a browser login from a Node app

Run your normal development command under the CLI. Pick a new recording name. The name has no effect on which provider is recorded.

```sh
doomer test record login -- npm run dev
```

Open the app in a private window. Sign in once with a test account through the real provider. When you see `Recorded 3 interactions`, stop the app with Ctrl+C. Inspect `.doomer/doubles/login/recordings/*.json`. The three v1 files describe the authorization redirect, token exchange and profile request. The first redirect is inferred from the two sides of the browser trip. The CLI saves the batch when the profile request succeeds, before the app finishes creating a session.

To try the same flow with a synthetic user, point the app at an isolated development database and run:

```sh
doomer test use login -- npm run dev
```

Open the app on localhost or 127.0.0.1 in a fresh browser session. Click the same sign-in button. A one-time URL on the app's own origin sends the browser to the recorded callback path with fresh state from the app and a generated code. The local double handles the two server-side fetch calls. The app still validates state and creates its own session. Use only trusted recordings. Never expose replay through a public tunnel or use a shared account database.

This experimental mode preloads a module in the child command via `NODE_OPTIONS`. It requires Node 20+, a private Unix socket and a single HTTP server process. It supports server-issued OAuth code redirects, a GET callback with code and state, a form token exchange with a client secret, and a bearer GET returning JSON with a `sub` field. Both backend calls must use global `fetch` in the callback. No application edits, SDK or separate `serve` command are required.

- The recording retains origins, paths and selected protocol metadata. It replaces personal fields with test values, omits signed tokens, and uses templates for state, codes and access tokens. Review paths before sharing. Your app's own logs are unchanged.
- Replay skips the provider's UI and cannot validate passwords, consent screens, signed ID tokens or domain membership. A new test identity may land on a signup or waitlist page.
- Unmatched direct fetches to recorded origins fail. Other traffic stays live, including a development relay's state registration if configured. Browser-side fetches, client-side redirects and other HTTP clients are outside this mode.
- Use multiple names with `test use` for separate OAuth recordings with distinct origins. For general HTTP recordings use the proxy below and `test serve`.

## Record a test API

Start a recording proxy in a directory without an existing github double. This example reads the language breakdown of a public GitHub repository.

```sh
doomer test record github --upstream https://api.github.com
```

In another terminal, send a request through the proxy.

```sh
curl -i http://127.0.0.1:4101/repos/golang/go/languages
```

The proxy forwards traffic to the live origin. Each completed capture writes a file under `.doomer/doubles/github/recordings/`. Stop with Ctrl+C and inspect the files before committing or uploading them. Use `--append` to add interactions with the same ordered origins and learning mode. By default the recorder accepts GET and HEAD. Use `--allow-writes` only with a disposable upstream where you intend to make real changes.

Use synthetic data. The recorder persists selected headers, paths, query strings, JSON or URL-encoded form requests and JSON or text responses. It forwards Authorization and X-API-Key to the configured upstream, excludes them from the recording, omits cookies, and rejects common sensitive query parameters and JSON keys. Secrets inside arbitrary strings, paths or unrecognized fields can still appear. Each request or response body is limited to 4 MiB.

## Record a single operation from an instrumented app

```sh
doomer test record login --observe
```

Run this from the same working directory as a development app that supports observations. Perform the operation once. The CLI learns the relationships, writes the complete batch and exits. Choose a new name for each capture. This mode requires Unix domain sockets.

The app sends one JSON array of up to 128 completed exchanges to `POST /observations` on the private `.doomer/record.sock` socket. Each item contains `upstream`, `request` and a single `response`. Sanitize the data inside the app before sending it. Use consistent test values for related fields. The CLI assigns ports in first-seen origin order and never forwards these requests. Applications without instrumentation can use the recording proxy.

## Learn relationships across requests

Use a disposable API and synthetic data. Point your application at the printed local URL for each upstream. The recorder forwards real requests, including writes when explicitly enabled. It does not intercept browser traffic automatically.

```sh
doomer test record orders --learn --allow-writes \
  --upstream http://127.0.0.1:9001 \
  --upstream http://127.0.0.1:9002
```

Suppose the first service creates a job and the second polls it. Send the create request to port 4101, then poll the returned ID on port 4102. Stop the recorder with Ctrl+C and inspect `.doomer/doubles/orders/recordings/`. Both files contain the same ordered `origins` and identify their own `upstream`. Each origin has its own port, even for identical paths. Run `doomer test validate orders`, then `doomer test serve orders` and repeat the calls with both upstreams stopped. Use the ID returned by replay.

The recorder writes ordinary v1 interactions with `dynamic: true`. Here are excerpts from the two files with the variable name shortened for clarity.

```yaml
request:
  method: POST
  path: /jobs
  form: {label: ["{{capture.label}}"]}
responses:
  - status: 201
    body: {id: "{{generate.job_id}}", label: "{{label}}"}
```

```yaml
request:
  method: GET
  path: /jobs/{{job_id}}
responses:
  - status: 200
    body: {id: "{{job_id}}", status: pending}
  - status: 200
    body: {id: "{{job_id}}", status: complete}
```

- `{{capture.name}}` binds a nonempty input string for this exchange. The recorder recognizes state, nonce and request correlation fields, and input strings of at least four characters echoed by the response.
- `{{generate.name}}` creates a synthetic string. Doomer recognizes common string IDs, cursors and sensitive outputs. Use `--generate ticket` to include a custom response field. Subsequent requests during the same recording process can refer to values already observed.
- `{{name}}` references a capture or generated value. Polling a generated ID has a separate response cursor. `{{consume.name}}` requires a previously issued value and invalidates it after matching, as with a one-use code.
- `{{secret}}` matches a nonempty sensitive input without storing its value. A bearer issued by the double must match the generated token. Use dummy credentials. Inspect every file for unrecognized private data, especially paths, free text and returned profile fields.

Templates occupy whole string values in JSON, form fields, query parameters, bearer tokens or individual request path segments. Form values are arrays, preserving repeated fields. Redirects store a `redirect` URL with query parameters. Relative and configured destinations resolve to the corresponding local ports. An HTTP loopback callback retains its recorded address. Other destinations and URL fragments are rejected. Cookie sessions, arbitrary HTML login screens, signed ID tokens and embedded string expressions are outside this format.

Learning uses local rules. Review the inferred relationships before committing. Use `--seed` to reproduce generated values and fault decisions for the same request order. Reset clears issued values and cursors. Dynamic recordings require a new capture for drift checks. Verify and refresh refuse to send templates upstream.

## Replay locally or in CI

```sh
doomer test validate github
doomer test serve github --seed 42
```

Repeat the curl command with the upstream offline. Matching uses method, escaped path, parsed query, declared headers and JSON body. An unexpected request gets a local 404. Each interaction advances independently through its responses and repeats the last one. Start several doubles with `doomer test serve github google-login`. Doubles use consecutive ports starting at 4101 in argument order, one per origin.

Use `--port` and `--control-port` for separate parallel workers. The control API listens on loopback. Wait for `http://127.0.0.1:4100/ready` before starting the application. Run the same command in a separate shell, a container with the CLI and fixtures mounted, or a CI background step. In a container, use `--host 0.0.0.0` for replay and expose only the required test ports to your test network.

## Exercise failures

```sh
doomer test fault github --failure-rate 0.1 --failure-code 503
doomer test logs github
doomer test reset github
```

The example gives each matched request a 10% chance of returning 503. Injected failures leave the recorded sequence in place. Run `fault` again to replace the settings. Reset clears the faults, cursors, logs and generated login grants and restarts the random sequence. A seed reproduces decisions for the same request order and settings.

Use the same flags on `serve` to start with failures enabled. Try `--latency 500ms --jitter 100ms`, `--disconnect-rate 0.05`, `--bandwidth 1048576` (bytes per second), or `--cut-after 32768` to interrupt a response after 32 KiB.

## Check for upstream changes

```sh
doomer test verify github --upstream https://api.github.com
doomer test refresh github/INTERACTION --upstream https://api.github.com
```

Replace INTERACTION with the filename stem from the verification report. Verification reports changed fields and exits nonzero on drift. Refresh rewrites changed baselines as formatted JSON and preserves separate overrides. Review the Git diff. Use `--token-env GITHUB_TOKEN` to supply a bearer token from the environment. Verification checks the selected origin against each recording. Replaying writes requires explicit `--allow-writes`. Select a single-response recording for verification. Generated services, sequences and imported fixtures without an upstream require manual review.

## Store a private version

```sh
doomer login
doomer test upload github
doomer test download github --dir ./scratch
```

Upload sends the selected recording and override files plus available GitHub repository, commit and path information to your signed-in account. Open the printed link to inspect that version. Download retrieves the latest upload under that name. Use `--version SHA256` to pin one. Choose a new destination so local edits are protected. Each file can be up to 8 MiB, with a combined 16 MiB limit and a 24 MiB transfer limit.

## Bring WireMock mappings

```sh
doomer test import payments --from wiremock ./mappings
```

Point at a directory of individual JSON stubs with simple filenames. The importer supports exact methods, url or urlPath, equalTo headers, inline body or jsonBody, status, response headers and fixedDelayMilliseconds. It rejects unsupported features such as templates, priorities and custom matchers.

## Write a double by hand

Create `.doomer/doubles/github/recordings/repository.yaml` in an empty example project.

```yaml
version: doomer.test/v1
request:
  method: GET
  path: /repos/example/monorepo
responses:
  - status: 200
    body:
      id: 42
      updated_at: "2026-01-01T00:00:00Z"
compare:
  body:
    /updated_at: datetime
```

Start `doomer test serve github` and call `curl -i http://127.0.0.1:4101/repos/example/monorepo`. To try a transient failure, put the following in `.doomer/doubles/github/overrides/repository.yaml` and restart the server.

```yaml
version: doomer.test/v1
responses:
  - status: 503
  - status: 200
    body: {id: 42}
```

An override replaces the entire response list for the matching filename stem during local replay. Verification always uses the baseline. Files can be YAML or JSON. Use letters, digits, hyphens and underscores for names, starting with a letter or digit.

## Generated services

For a real read-only Git remote, create `.doomer/doubles/github-clone/recordings/repository.yaml` with this recipe. The CLI uses the installed Git executable to generate a temporary bare repository with a deterministic binary payload and a revision file.

```yaml
version: doomer.test/v1
kind: git
commits: 100
sizeMiB: 8
```

```sh
doomer test serve github-clone --cut-after 32768
```

Run `git clone http://127.0.0.1:4101 interrupted` from another shell. The pack should be interrupted. Run `doomer test reset github-clone`, then clone into a fresh directory. Increase sizeMiB up to 2048 and commits up to 100000 as local resources permit.

For Google sign-in, create `.doomer/doubles/google-login/recordings/provider.yaml` and run `doomer test serve google-login`.

```yaml
version: doomer.test/v1
kind: google-login
redirectURI: http://127.0.0.1:3100/auth/callback/google
```

Configure your test application's authorization, token and user info URLs on the double's origin at `/o/oauth2/v2/auth`, `/token` and `/v1/userinfo`. Use dummy credentials and an isolated database. The local provider accepts synthetic .test email addresses, returns the supplied state to the pinned loopback callback, issues single-use codes and returns a verified test identity. It implements the access-token login flow only. Each generated service uses a single recipe.

## HTTP file reference

[JSON Schema for v1](../schema/test-double.v1.schema.json) describes the documents. The CLI enforces additional size, origin and data checks. The discovery root defaults to `.doomer/doubles` under the working directory. Pass `--dir PATH` to use another root.

- `version` is required. Unknown versions and fields fail validation.
- `upstream` is the origin used for live verification. `recordedAt` is the capture time. Both are optional for hand-authored replay.
- `request` requires a method and escaped path. `query` is the encoded string without a question mark. Request query key order is normalized. Set `ignoreQuery: true` to match any non-sensitive query. Headers are string pairs and match by case-insensitive name and exact value. If supplied, `body` matches a JSON value, ignoring object key order and whitespace. Overlapping matches return an error.
- `responses` contains at least one response. Each requires an HTTP status. Set optional `headers`, JSON `body` or raw `text`, `delay` (e.g. 250ms), and `disconnect` (boolean). A disconnect closes the connection before headers. Repeated captures with a changed response append to the sequence. Identical consecutive responses below status 400 coalesce. Repeated errors stay in the sequence so tests can exercise retries.
- `compare.headers` maps header names to rules. Date, ETag, Last-Modified, X-RateLimit-Remaining and X-RateLimit-Reset compare presence by default. `compare.body` maps JSON pointers to rules. Choose `exact` (default), `present` (retain presence), `integer`, `datetime` (RFC 3339) or `ignore` (including missing fields). Arrays compare in order. Accepted volatile values keep their recorded representation on refresh.

## Control from a test runner

Use the loopback HTTP control API from the test process. GET `/ready` returns 204, GET `/doubles/github/logs` returns the latest 500 events, and POST `/doubles/github/reset` accepts an empty JSON object. POST `/doubles/github/fault` replaces the fault settings. Send Content-Type application/json for POST. Durations here are integer nanoseconds.

```sh
curl -X POST http://127.0.0.1:4100/doubles/github/fault \
  -H 'Content-Type: application/json' \
  -d '{"failureRate":0.1,"failureCode":503,"latency":10000000}'
```

Other fields are `disconnectRate`, `jitter`, `bandwidth` and `cutAfter`. The two probabilities must sum to at most one. In CI start a separate process per worker and terminate it on teardown. Only replay binds to the address set by `--host`.

## Share a verification with the workspace

For an approved static recording, set UPSTREAM to its trusted origin. From the
repository root, write a new file and inspect it before committing.

```sh
mkdir -p .doomer/verifications
doomer test verify github --upstream "$UPSTREAM" --report .doomer/verifications/github.json
```

The report includes the name, content digest, UTC timestamp and matched or
drift status. Drift still exits nonzero. Transport errors and incomplete checks
produce no report. To replace an existing result, write to a new path and review
it before replacing the previous file. Test reads the committed result from the
default branch. It is repository-provided evidence, not a signed attestation.
