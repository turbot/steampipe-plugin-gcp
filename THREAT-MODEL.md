# Threat model

This file names what the Steampipe GCP plugin protects, who can reach it from outside, where
trust changes hands and what holds each boundary. It is written for reviewers and auditors: a
change that touches a boundary below should be read against its control, and a change that
weakens a control should say so.

The plugin is a read-only query layer. It runs inside the user's Steampipe process, reads
Google Cloud APIs with the credentials the user gives it and returns rows. It has no server
and takes no input from the network except Google's API responses.

## Assets

| Asset | Where it lives | Why it matters |
|---|---|---|
| GCP credentials | The connection config's `credentials` (a file path or inline JSON), the file named by `GOOGLE_APPLICATION_CREDENTIALS`, the gcloud application default credentials file | A service account key or user credential grants whatever access its owner has in GCP. |
| Impersonation tokens | The connection config's `impersonate_access_token` (a short-lived OAuth 2.0 token) and the tokens minted for `impersonate_service_account` | A bearer token is usable by anyone who holds it until it expires. |
| Cloud data read by queries | Rows returned from Google APIs | The plugin only reads, but what it reads can be sensitive (IAM policies, secrets metadata, KMS key metadata). |
| The published plugin | The OCI image published to the registry (GHCR) and the Steampipe Anywhere release files on the GitHub Release | Users install and run it with their credentials in reach. A tampered build runs with those credentials. |
| The release path | Tags `v*`, the release App's key, the org tokens and the Slack webhooks, held as Actions secrets (the plugin itself holds no signing key) | Whoever can push a tag, or change code a tag runs, can publish a build. |

## Actors

| Actor | Trust |
|---|---|
| The connection config's author (the person who edits `~/.steampipe/config/gcp.spc`, or the service that writes it) | Trusted. They choose the credentials, the project, the impersonation target and the error-ignore patterns. The plugin checks a credentials JSON they supply before use (boundary 1), so a config cannot send tokens to a host outside Google. |
| The query author (anyone who can run SQL against the connection) | Partly trusted. They choose which tables and which quals run, and so which GCP calls are made, but they do not set credentials or config. They can see every row the connection's credentials can read. |
| Google APIs | Trusted for authenticity (TLS to Google's endpoints through the official client libraries), untrusted for content: response text and error messages are data. |
| The local machine's environment (`PATH`, `GCP_PROJECT`, `CLOUDSDK_CORE_PROJECT`, `GOOGLE_CLOUD_QUOTA_PROJECT`, `GOOGLE_APPLICATION_CREDENTIALS`, the gcloud config) | Trusted as the user's own. It is read, never written. |
| Release maintainers and the maintainers of the shared workflows | Trusted to publish. Their access is the root of trust for the published plugin. |
| A contributor opening a pull request | Untrusted. Their code is built and tested in CI, which must not give them secrets or write access. |

## Boundaries and controls

### 1. Connection config to credential loading

`gcp/utils.go` `setSessionConfig` turns the connection config into Google client options.

- `credentials` goes through `pathOrContents`. A value that is an existing file (after `~`
  expansion) is read; a value that starts with `/` or `\` but is no file is an error; anything
  else is taken as inline JSON. The contents are not logged by the plugin.
- The JSON is then checked by `validateCredentialsJSON` (`gcp/credentials_validation.go`) and
  passed to `option.WithAuthCredentialsJSON` with the type the check returned. Only
  `service_account`, `authorized_user`, `impersonated_service_account`, `external_account` and
  `external_account_authorized_user` are accepted. Each URL the JSON names for a token request
  (`token_uri`, `token_url`, `token_info_url`, `revoke_url`,
  `service_account_impersonation_url`, and those of an impersonated account's
  `source_credentials`) must be https on the Google service that field is for: `sts`,
  `iamcredentials` or `oauth2` on `googleapis.com` (the `token_uri` of a service account key or
  an authorized user may also be `accounts.google.com`). Anything else is refused before the
  auth library sees it.
  Its errors name the field and the offending host, scheme or type, never the whole URL or the
  credential contents.
- Control: the config author is trusted, so the control is that credentials are read only from
  the places the config and the standard Google environment name, and never from a query or a
  response, and that a `credentials` JSON in the connection config cannot point token requests
  outside Google. The check covers only that setting: the file named by
  `GOOGLE_APPLICATION_CREDENTIALS` and the gcloud application default credentials, which the
  Google library loads when `credentials` is not set (and which `impersonate_service_account`
  starts from), are the user's own files and are not checked by the plugin. A query author
  cannot set or read `credentials`.
- `setSessionConfig` returns an error, not a panic, on a bad path, a failed credentials check
  or a failed impersonation setup. Every `*Service` function, and the tag binding table,
  returns that error, so the query fails with a message naming the setting.

### 2. Impersonation

- `impersonate_access_token` is served by `gcp/token_source.go`
  (`connectionConfigTokenSource`). It re-reads the token from the connection config on every
  `Token()` call through the SDK's locked accessor, so a rotated token is picked up within
  about 60 seconds. The token is returned with a 60 second expiry so the Google transport
  re-asks often. A missing or wrongly typed config is an error, not an empty token, and a
  panic inside `Token()` is turned into an error.
- `impersonate_service_account` uses `impersonate.CredentialsTokenSource` with the
  `cloud-platform` scope on the ambient credentials. Google's IAM decides whether the caller
  may impersonate the target; the plugin does not widen that.
- Control: the token never leaves the process except in the `Authorization` header of requests
  to Google's API endpoints, built by the official client libraries. Neither the token source
  nor its errors include the token value.

### 3. The gcloud CLI call for the default project

`gcp/utils.go` `activeProject` picks the project from, in order, the connection config's
`project`, `CLOUDSDK_CORE_PROJECT`, `GCP_PROJECT`, and last `getProjectFromCLI`, which runs
`gcloud config get-value project --format object`.

- The command and its arguments are fixed. No query value, config value or API response is
  placed in the argument list, and no shell is used on Linux and macOS, so there is no command
  injection surface.
- On Windows the plugin runs `cmd.exe /c gcloud` from `%windir%\system32` with `PATH` set to
  the default Cloud SDK `cloud_env.bat` locations, so that a `PATH` entry the caller controls is
  not used to find the CLI. `cmd.exe` also searches the working directory first, so the
  process's working directory should not be writable by others.
- On Linux and macOS `gcloud` is found through `PATH`. Control: `PATH` belongs to the user who
  runs Steampipe. The process runs with that user's rights and nothing more. This is the
  residual risk: anyone who can change that user's `PATH` already runs code as that user.
- The CLI's stderr is returned in the error message. It is the user's own CLI output and holds
  no credential the plugin passed in.

### 4. Google API clients

`gcp/service.go` builds one client per service (`*Service` functions) from the options above,
and caches it in the connection cache.

- Every client is built from the same `setSessionConfig` options, so the credential, the
  impersonation and the quota project (`quota_project` or `GOOGLE_CLOUD_QUOTA_PROJECT`) apply
  uniformly. A new service function should call it and should not build its own credentials.
- All traffic goes to Google's API endpoints over TLS through the official client libraries.
  The plugin sets no custom transport and no `InsecureSkipVerify`; its one custom endpoint is a regional `*-aiplatform.googleapis.com` host.
- The plugin only calls read methods (list, get, search). It writes nothing to GCP, so a
  query cannot change cloud state. A change that adds a call that mutates state would break
  this and needs its own review.
- Response content is untrusted: it is mapped into columns and never executed or used to
  build a command.
- `ignore_error_codes` and `ignore_error_messages` (`gcp/ignore_error_predicate.go`) are set
  by the config author. They hide errors, not data. A message pattern that is not a valid regular expression panics
  with a message naming the setting once a query hits an error, and the query fails.

### 5. Release and publish workflows

Tags `v*` publish the plugin. The path is:

- `.github/workflows/shipyard-release.yml` and `shipyard-pr.yml` call the shared
  `turbot/shipyard-workflows` workflows at `@v0`. `v0` is a floating tag that moves with each
  release of that repo, so a release there reaches this repo's release job without a change
  here. This is the widest exposure in the release path: that job (`router.yml`) is passed the
  release App key and the org tokens and holds `contents`, `packages` and `id-token` write.
  Controls: the shared repo's own review rules, `permissions: {}` at the top of the file with
  each job's rights set explicitly, and, for pushes and manual dispatches, an `if:` that admits
  only a non-bot actor or one of the listed release bot IDs. That `if:` does not cover
  `pull_request` and `pull_request_review` events, which reach the job without an actor check;
  GitHub withholds secrets from a pull request opened from a fork, so those reach it only from
  branches in this repo.
- `.github/workflows/registry-publish.yml` publishes the OCI image to GHCR. It is pinned to a
  commit of `turbot/steampipe-workflows`, not `@main`, so a later change there cannot reach the
  publish. It passes no secret: it uses the job's own `GITHUB_TOKEN` with `packages: write`.
- `.github/workflows/steampipe-anywhere.yml` builds the Anywhere components and adds them to
  the GitHub Release. It calls `turbot/steampipe-workflows` at `@main` and holds
  `contents: write`, because the org's ARM64 runners only run it at `main`. A change merged to
  that `main` therefore reaches this repo's release without a change here. The control is that
  repository's own review rule (a code owner's review and signed commits). A reviewer of a change here
  should treat the `@main` call, like `@v0` above, as trusted code from another repo.
- `.github/workflows/test-pr.yml` runs build, tests and lint on pull requests with
  `contents: read` only, and checks out with `persist-credentials: false`. `test-candidate.yml`
  does the same for a release candidate. Third-party actions are pinned to commit SHAs.
- Control on the tag itself: `.github/shipyard.yml` has the central release App make the tag
  and a draft GitHub Release. A hand-pushed `v*` tag runs the same publish workflows, so tag
  rights on the repo are release rights and should stay limited to maintainers.
- `shipyard-pr.yml` runs on `pull_request_target` and `issue_comment`, so it runs in the base
  repo's context. It passes no secrets, and its token has `contents: read` with write on pull
  requests, issues, statuses, actions and `id-token`. The shared workflow it calls must never
  check out or run the pull request's code. Reviewers of a change to it should check that.

## Out of scope

- A compromised user machine or Steampipe process: it already holds the credentials. A config
  author is trusted (see Actors); boundary 1 stops a `credentials` JSON from sending tokens
  outside Google, but not an author who chooses which credentials, project or impersonation
  target the plugin uses.
- Which GCP resources a credential may read. That is set in Google IAM, and the plugin's job is
  only to use the credential it is given and nothing more. Use the least privileged read-only
  role.
- The Steampipe SDK, the Steampipe CLI and the Google client libraries, beyond keeping their
  versions current (`go.mod`).
- The integration tests in `gcp-test/`. They create real resources with Terraform and run only
  by hand, with the maintainer's own credentials.

## Keeping this file true

Update it in the same change when a change:

- adds a way to supply credentials or a new config argument that holds a secret;
- runs a program, opens a file or makes a request outside the Google API clients;
- adds an API call that changes cloud state;
- adds or changes a workflow that runs on a tag, holds a secret or calls a shared workflow, or
  moves a pinned reference to `@main`.
