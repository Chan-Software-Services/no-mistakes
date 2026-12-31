# AGENTS.md

This repository is a Go CLI app named `no-mistakes`.
The binary entrypoint is `cmd/no-mistakes`; implementation code lives under `internal/`, and the package names there are the layout map (CLI in `internal/cli`, daemon in `internal/daemon`, pipeline and steps in `internal/pipeline`, agent adapters in `internal/agent`, terminal UI in `internal/tui`, shared infrastructure in `internal/git`, `internal/ipc`, `internal/config`, `internal/db`, `internal/paths`, `internal/types`).
Build, test, and release commands are owned by the `Makefile`; read it for the full target list instead of relying on a copy here.

Safest local verification sequence after non-trivial changes:

- `gofmt -w .`
- `make lint` (generated-skill drift check plus `go vet`)
- `go test -race -timeout 30m ./...` (the e2e suite is behind the `e2e` build tag and excluded; go's default limit of 10 minutes a package is too short for a healthy package on a busy machine)
- `make e2e` when touching agent integrations, the e2e harness, or recorded fixtures
- `go build -o ./bin/no-mistakes ./cmd/no-mistakes`

## Where detail lives

- User-facing semantics: the docs site under `docs/src/content/docs/` (`reference/repo-config.md` and `reference/global-config.md` own config keys, `reference/pipeline-steps.md` owns step behavior, `reference/environment.md` owns env vars and telemetry, `concepts/gate-model.md` and `concepts/daemon.md` own those models).
- Per-area implementation maps (owning functions, invariants, regression lists): `.agents/skills/<area>/SKILL.md` (`.claude/skills` is a symlink to it). Read the matching skill before changing that area.
- `skills/no-mistakes/SKILL.md` is generated from `internal/skill/skill.go`; never hand-edit it, `CHANGELOG.md`, or other generated files.

## Invariants every change must keep

- Repo config trust boundary (security): `commands.*` and `agent` come from the trusted default branch at a pinned, freshly fetched SHA and the run fails closed when that config cannot be read; `allow_repo_commands` is trusted-only and defaults false. Every other trusted-only field listed in `reference/repo-config.md` stays trusted-only regardless of `allow_repo_commands` (`pr.base_branch` is the one opt-in exception). No trusted-config selection may depend on a pushed-branch field, and `review.path_instructions` matches the complete changed-file set, never the `ignore_patterns`-filtered one. Owner: `repository-routing-security` skill.
- Under `disable_project_settings`, only adapters with verified effective suppression of the target repo's project instructions may launch; anything unverified fails closed (Grok is refused, and an `acp_registry_overrides` entry for `omp` fails closed). Owner: `repository-routing-security` skill.
- An existing PR's live forge base outranks a since-changed `pr.base_branch`, and PR lookup matches by branch alone so a base change never opens a duplicate PR. Owner: `pr.base_branch` in `reference/repo-config.md`.
- Repository `gates` can never skip, reorder, or replace a core step, and `--skip` refuses gate names. Only `rebase`, `review`, `test`, `document`, and `lint` are anchors; a run's gate list is pinned once and an unparseable pin fails recovery closed. Owner: `repository-routing-security` skill.
- Project commands start only through `runStepShellCommand` and worktree git only through `internal/git` or the steps' `stepGitRun` helpers, which is how both honor the global-only `command_launcher`; git that reaches a remote runs in the gate, and with the setting or on a reftable gate the provider CLIs run in `git.ForgeDir`'s directory. Owner: `repository-routing-security` skill.
- A per-run Pi pin is immutable and fully validated before it supersedes an active run.
- Test: pass/fail scenarios must be live and untested ones need a reason; `untested` never parks; the evidence turn is unconditional; the analyzer correction turn stays correction-only (no tools, scenario reruns, or external operations). Do not weaken these to avoid the analyzer correction retry.
- Test verdicts: `no-go` parks as an auto-fixable error, `inconclusive` parks for an operator decision, and `no-surface` does too unless trusted `test.no_surface_paths` covers the complete changed-file set, when the gate records `test-no-surface-skip` and goes on, a `fail` scenario with any verdict but `no-go` is rejected, `no-surface` with any live or pass/fail scenario is rejected, and the attestation omits `live_validation` once the head moves past the validated one. Owner: `pipeline-review-and-agents` skill.
- Review: an unreadable review never passes (bounded schema reruns, fix-mode turns never retried); a clean review certifies the head only with `reviewed_paths` covering every trusted reviewable path; a selected finding leaves the append-only outstanding set only on positive coverage or an explicit operator decision, except a selected finding with no file anchor, which can never match coverage and clears only on a positive verification round covering every reviewable path that no longer reports it (upgrade compat for pre-removal recorded-decision findings). Recovery never lets a reused positional finding ID alias an unrelated finding as selected (`retainFindingIDsByIdentity`). The loop is bounded only by `auto_fix.review` and the gate.
- Review retries: findings come only from the attempt that validates; Claude's `error_max_structured_output_retries` fails the step with no second retry layer; a crash-resumed fix round fails closed, and a validation restart at Review starts a fresh carry set. Owner: `pipeline-review-and-agents` skill.
- The review conversation is opt-in (trusted `review.conversation`, off by default), and the on prompt is the off prompt plus the question protocol section appended last, nothing else. Owner: `review-conversation` skill.
- There is no review round cap and none may be added. Owner: `review-conversation` skill.
- An unanswered review question reuses the existing approval park; do not add a durable "waiting-on-answers" step status. Owner: `review-conversation` skill.
- An open review question is resolved by an answer, never a verdict: every automatic resolver stands aside on `pipeline.HasUnansweredReviewQuestion`, keyed on the category, never the `question-` ID prefix. Owner: `review-conversation` skill.
- An approval override is never a silent clean pass: CI overrides and qualifying Test exceptions record their unresolved condition and surface as `passed-with-override`; do not reuse the configured-command `override_reason` for every Test approval. `verify.py` refuses a configured-command Test override unless trusted `test.allow_approve_over_failure` records a reason, and a CI-repair restamp never copies a previous `allow_test_command_override`. Owner: `pipeline-review-and-agents` skill.
- The CI step never counts or limits fix rounds (the executor enforces `auto_fix.ci`); review-bot checks park as ask-user and never spend a round; a published repair must call `sctx.MarkRunning()`, and after a repair a still-red check without fresh evidence keeps the monitor waiting rather than re-escalating. Classification reads provider structure only. Owner: `ci-monitor` skill.
- Screens run their bubbletea program through `teaprogram.Run`, never `tea.NewProgram(...).Run`: bubbletea v1's own signal handler hangs a program signalled while it closes.
- `types.Finding` fields are copied explicitly by `Finding.UnmarshalJSON` and `findingWire`; a new field must be added there or it drops on every parse.
- The Rebase step only moves the head forward and only merges, through `internal/pipeline/steps/integrate.go`: the one shared `mergeIntoWorktree` (the CI conflict repair must reuse it, never a second integration path), its result verified, and publication is a fast-forward without `--force` when the remote head is an ancestor of the pushed head; any other update of an existing branch that `resolveForcePushDecision` allows uses a `--force-with-lease` anchored to the remote head it read. No agent ever resolves a conflict: a conflict on any target restores the step-entry head (verified, fail-closed) and parks one `ask-user` finding per file. `rebase.strategy` accepts only `merge`. Owner: `branch-sync-and-push-safety` skill.
- Push attests the proposed head in an existing PR before pushing, and an attestation write failure aborts the push; the protocol is single-publisher by design (no cross-publisher coordination without a separate requirement).
- Private-mirror reconciliation archives a branch's exact head before deleting its ref and restores that archive when settlement fails and no intervening ref appeared; `push.go` settles shared gate/worktree refs only once. Owner: `concepts/gate-model.md`.
- OpenCode 1: a failed turn that already ran a tool is never retried or sent through the prompt-only fallback (both replay its side effects in a fresh session), and retry trusts opencode's `isRetryable`, never substring matching. Errors decode from the nested `data` payload, and the general `info.error` branch stays after the tool-choice conflict checks that trigger the fallback. Owner, and where new drift is recorded: comments in `internal/agent/opencode*.go`.
- Provider CLIs: glab's auth check is host-scoped and `glab mr update` never gets `-y`; every tea call carries `--login`, tea's list and single-PR JSON shapes stay separate structs, retargeting uses `tea api --method PATCH`, `CreatePR` re-lists instead of scraping stdout, Gitea runs are picked by highest run ID, and Gitea `MergeableState` stays declined. Owner, and where new drift is recorded: comments in `internal/scm/gitlab/gitlab.go` and `internal/scm/gitea/gitea.go`.
- No image or video of the work leaves the machine: the PR step uploads nothing and posts no PR comment, an image or video artifact renders as its caption only (no URL, path, file name, or link), `neutralizePRMedia` breaks media embeds and media links in every pipeline-generated PR-body source, the attestation rewrite of an existing body included, but never in author-owned live text; `prMediaTargetKind` is the one owner of what a media link target is. `store_in_repo` publication and PR-body embedding accept only text evidence, by the allow-list `evidence.IsPublishableText`, never a list of types to keep out, and a non-media artifact is named by a label, never a local path or file name. `test.evidence.attach_media` is a parse-only tombstone like `jev`. Owner: `pr-publication-safety` skill.
- The raw review conversation is never published: evidence publication skips `reviewqa.DirName` whole. Owner: `review-conversation` skill.
- Custody recovery fails closed without Git mutation on any missing, moved, or ambiguous evidence; plain `--recover` still refuses (`--recover --keep-local` is the explicit discard), and keep-local never selects an archive. Owner: `branch-sync-and-push-safety` skill.
- `require-no-mistakes` reads PR facts from a live API lookup and fails closed when it cannot, never from a possibly stale replayed event.
- `axi status` and `axi logs` resolve an implicit run from the caller's current branch only; there is no repo-wide fallback, and every explicit `--run <id>` selection is observation-only (no bare `axi respond` command, since a newer run on that branch could receive it). Owner: `resolveRun` and the status comments in `internal/cli/axi_query.go`.
- `agent.MemoryFilesRule` limits independently initiated memory-file edits, not review of those files or prompted fixes; the document step may only correct factually wrong content. Do not reintroduce exhaustive doc-sweep language into the document prompt. Owner: `documentation-guidance` skill.
- The combined document+lint pass never silently drops the lint duty (any doubt falls back to lint's own pass), uncategorized findings fail safe to the stricter documentation gate, and a configured `commands.lint` stays a deterministic gate.
- `runs.awaiting_agent_since` is set exactly while a gate is parked; it is observability only and never changes gate resolution. Owner: `pipeline-review-and-agents` skill.
- The daemon's effective environment comes from the login-shell probe at startup, never from the service definition's bootstrap `PATH`; only a missing shell binary is waited for, and only at startup. Owner: `daemon-runtime` skill.
- Telemetry: read-only surfaces (`axi` home/status/logs, `status`, `runs`) emit no remote telemetry. Performance detail stays local; prompts, outputs, diffs, and raw command arguments are never stored (`TestAgentInvocations_PrivacySafeShape`), and run IDs, paths, and session identities are never sent remotely; a not-reported metric is stored as NULL, never a fabricated zero. Owner: `reference/environment.md`.
- `no-mistakes update` reads only `channels.json` from the release-asset CDN, never `api.github.com`, and `release.yml` must call the channel publisher after `finalize`. Owner: `release-signing` skill.
- The retired `jev` config key stays a parse-only tombstone; do not repurpose it.

## Test and CI conventions

- Pipeline-step tests put the non-race `internal/pipeline/fakecli` helper on PATH as `gh`/`glab`/`git`, and use `internal/testgit.RealGit` for the real binary. Never re-exec the race-instrumented test binary as those names.
- CI-monitor tests live in `internal/pipeline/steps/citest`; keep both packages under `go test ./...`, not behind the `e2e` tag.
- The rest is owned by the `testing-conventions` skill.

## Maintaining this file

Keep this file for knowledge useful to almost every future agent session in this project.
Do not repeat what the codebase already shows; point to the authoritative file or command instead.
Prefer rewriting or pruning existing entries over appending new ones.
When updating this file, preserve this bar for all agents and keep entries concise.
