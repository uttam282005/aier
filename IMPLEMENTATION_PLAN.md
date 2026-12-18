# AI engineer · Final implementation plan

Build a Go service that takes a delegated Linear ticket through verified merge on GitHub. First measure whether a coding agent can resolve the pilot repository's real tickets, before building any service code. Then build one thin path from Linear delegation to a merged GitHub PR: one repository, one PR, one agent. Widen it only where the pilot needs it. Multi-repository delivery, merge queues, a second agent adapter, and provider-neutral contract suites wait for pilot evidence.

[System design](SYSTEM_DESIGN.md) · [Go repository layout](REPO_LAYOUT.md) · [Product decisions](PRODUCT_DECISIONS.md)

## Phase overview

| Phase | Deliverable | Completion check |
| --- | --- | --- |
| 0 | Agent feasibility experiment and pilot decisions | The headless agent's result on about 20 historical tickets is recorded. |
| 1 | Go bootstrap and durable Linear intake | Duplicate deliveries and a process restart preserve one workflow and one acknowledgement within Linear's ten-second window. |
| 2 | One Linear ticket through one agent-written PR to merge | The agent's PR merges through GitHub auto-merge, pause stops the merge, and Linear closes only after GitHub confirms the merge. |
| 3 | CI and review follow-up loop | The agent fixes a failed check and a routine review comment on the same PR and resumes from a fresh worker. |
| 4 | Approval and human control from Linear | Consequential changes need an approval tied to the current head SHA. Stale commands and late worker results cannot write. |
| 5 | Deployable pilot | A maintainer can run, pause, and recover a test installation in the pilot environment. |
| 6 | Twenty-ticket pilot | Report all 20 outcomes against the goal of 16 merges without human code involvement. |

## Phase 0 · Agent feasibility and pilot decisions

No service code. This phase tests the riskiest assumption, that the selected agent can produce mergeable changes for this team's tickets, before any infrastructure is built for it.

- Choose the pilot repository and pick about 20 recently closed tickets that would fit the pilot: small bugs and features in a single repository. For each one, check out the parent commit of the human fix in a disposable container. Run the approved agent headless (`claude -p` or `codex exec`) with the ticket text and the repository guidance.
- Judge each result with the repository's own tests and CI, plus a quick maintainer read of whether the change would have been accepted. Record the pass rate, the failure modes, wall-clock time, and model cost per ticket.
- Note whether the pilot repository requires an approving human review. If it does, the pilot records what each reviewer did with the agent's PR ([Product decisions](PRODUCT_DECISIONS.md)).
- Confirm on the pilot repository that GitHub auto-merge is available and how it behaves when someone else pushes after auto-merge is enabled. Check whether Linear's GitHub automation moves an issue to Done when a linked PR merges, and configure it so the workflow controls completion.

**Completion check.** The experiment results are written down. A low pass rate is a signal to adjust the ticket selection or agent setup before investing in Phase 1.

## Phase 1 · Bootstrap and durable Linear intake

- Create the Go module and the `aier` command, with `serve`, `worker`, and `migrate` modes. Read the database URL and provider credentials from named environment variables or deployment secrets. Document local setup, test commands, and how to reset the disposable database. The default Go tests run with no external account credentials.
- Add embedded, checksummed SQL migrations serialized by an advisory lock. The migrator from the reverted commit `c4afa26` is a good starting point. Gate PostgreSQL tests on `AIER_TEST_DATABASE_URL`.
- Verify the Linear signature over the raw request bytes and check the delivery timestamp. Confirm how Linear retries interact with the timestamp window before setting the tolerance. Map the payload to a configured connection. Log a delivery from an unknown workspace or project and create no work for it. Never drop one silently.
- Add the `integration_connections`, `resource_references`, `deliveries`, `workflows`, `ticket_conversations`, and `jobs` tables. The acknowledgement job's row records its outcome, so `external_actions` arrives in Phase 2 with the first writes that need recovery probes. Keep all SQL in `store`. Adapters parse and call providers but do not open transactions. Commit the delivery, the workflow, and the acknowledgement job in one transaction keyed on `(connection_id, delivery_id)`. Key the workflow on a connection-scoped ticket reference.
- Acknowledge the Agent Session right after the receipt commits, from the request path or a goroutine it starts, so the reply does not wait for worker polling. The persisted job is the fallback. If the immediate acknowledgement fails, a worker retries it, and the recorded external action prevents a duplicate.
- Add short job leases claimed with `FOR UPDATE SKIP LOCKED`, lease tokens, and lease recovery.
- Before authorizing work, fetch the app's own user ID (`viewer`), the issue's delegate, and its project. Record eligibility at intake. A mention without delegation, or an issue outside the connection's allowed projects, gets a reply in Linear and creates no work. The workflow stays in intake, so a later delegation is assessed again.
- Run due jobs in a separate `aier worker` process. It retries failed jobs with backoff and reclaims jobs whose lease expired because their holder stopped. A retried acknowledgement first checks the session's activities, so a lost response does not post it twice.
- Attach follow-up messages (`prompted` events) to the session's workflow and keep their text for later phases. Until Phase 2 answers them, reply with a fixed message so Linear does not wait on the session.

**Completion check.** Deliver the same signed event twice and concurrently, simulate a crash after the receipt commits, and restart the worker. Observe one workflow and one logical acknowledgement, sent within ten seconds of session creation. Test an expired lease, an invalid signature, an unknown workspace, an unauthorized project, and a second session for the same active ticket.

## Phase 2 · One ticket through one agent PR to merge

- Connect a dedicated test Linear project and a GitHub App installation with one test repository. Use the installed app identity for provider writes and never give it a bypass role.
- Implement the attempt contract and an isolated runner for the agent chosen in Phase 0. Give each attempt a pinned repository snapshot, the ticket context, and budgets. Return a validated patch, input revision, captured command results, and a handoff summary. Store artifacts privately with integrity metadata. Keep integration write credentials and database access in the control plane. Tests use a deterministic runner that returns a known patch.
- Assess a delegated issue with the agent before coding. Post the intended behavior and acceptance criteria, and ask in Linear when an answer would change it. Redirect a ticket that needs more than one repository or PR, and count it in the pilot report as redirected. Propose a smaller scope for oversized work, and route incidents or production operations to the team. When work begins, move the issue to the team's first started status.
- Persist the accepted scope and its single required change before publishing. Publish on a stable service-managed branch, open the PR, and link it and the verification evidence in Linear.
- For a routine change, enable GitHub auto-merge with the verified head SHA (`expectedHeadOid`), so GitHub enforces required checks, reviews, and up-to-date rules at merge time. If Phase 0 showed auto-merge unavailable or unsafe on the repository, request a direct merge with the expected head SHA instead. Do not re-implement GitHub's merge rules in the service.
- Implement installation and ticket pause and cancel through `control_version` from the start. When claiming a mutation, check installation, ticket, and control version in the transaction that marks the action in flight. A pause invalidates pending work and disables auto-merge on any open agent PR. If a merge already landed, report it.
- Record each intended write before dispatch. On a timeout or restart, look for the reserved branch, the PR, the auto-merge state, or the Linear update before retrying. Fetch current provider state after a missed webhook.
- On the merged webhook or reconciliation, confirm the merge with GitHub under the workflow lock. Then record two ordered actions: post the final evidence, then set the issue to Done.

**Completion check**

| Exercise | Required result |
| --- | --- |
| Delegate a real bug in the test repository and let the service finish it. | The agent's PR merges, and final evidence reaches Linear before Done. |
| Lose the PR creation response, and separately suppress the merge webhook. | The dispatcher recovers the same PR. Reconciliation detects the missed merge and finishes the ticket once. |
| Pause after auto-merge is enabled but before checks finish. | Auto-merge is disabled and nothing merges. Resuming re-evaluates the current head and turns auto-merge back on. |
| Pause after planning an action, then restart the dispatcher before it claims the action. | The persisted pause prevents the provider call. |
| Push an outside commit to the agent branch after verification. | The service does not merge the new head on the strength of the earlier evidence. |

## Phase 3 · CI and review follow-up

- Use a CI failure or actionable review feedback on the current head to schedule a bounded next attempt. Update the same branch and reply in the original review thread with what changed and how it was verified. Resolve routine threads and leave sign-off requests or disagreements open.
- If the branch has moved, use the new head as input. A worker result built on an earlier head cannot overwrite a human push.
- Separate a temporary runner failure from a failing test. Resume from the published branch and the persisted handoff. Stop at the ticket budget with a visible blocker in Linear.
- Before enabling agent pushes on the pilot repository, verify that its CI can run proposed changes with limited credentials. Route edits to privileged build configuration to maintainer review before they are published.

**Completion check.** Fix a real bug, handle a failed check and a routine review comment, and merge the same PR. Kill an attempt and resume from a fresh worker. Verify that code and evidence survive a control-plane restart and that the worker cannot use the app's integration credentials.

## Phase 4 · Approval and human control

- Expose approve, pause, resume, cancel, and take over as Linear commands. Check the actor's stable Linear identity and role for each command, and deduplicate by source message. On pause or takeover, advance the control version and post the suspension ID with the exact resume or handback command. Accept that command only while the ID matches the current suspension.
- Request explicit approval for breaking public APIs, access changes, migrations that transform or delete existing data, removal of user-facing behavior, repository-specific rules, and gaps in verification. Tie each approval to its request ID and the PR's head SHA. Any new push invalidates it and needs fresh evidence and a new approval.
- Reconcile writes already sent during a pause or takeover, report the observed outcome, and resume only from the latest issue and PR state.

**Completion check.** Change a PR after approval and confirm that the old approval no longer allows a merge. Pause, resume, then take over while a write is in flight. Deliver a delayed resume for the old pause and a late worker result. The takeover stays active, the agent sends no new code writes, Linear reports the in-flight outcome, and only an authorized handback for the current takeover restarts work.

## Phase 5 · Pilot deployment

- Deploy the webhook receiver, background worker, PostgreSQL, private artifacts, and a separate network-restricted runner in the approved environment. Configure model access, repository permissions and CI triggers, allowed egress, budgets, retention, and a maintainer-controlled installation pause.
- Add operator visibility for acknowledgement latency, queue age, uncertain writes, failed attempts, and model usage. Exercise backup and restore, running read-only reconciliation before writes resume.
- If pilot decisions happen in Slack, add ticket-linked mentions and milestone updates. Keep approval and assignment in Linear.
- Revoke the GitHub connection with an outstanding action and confirm that dispatch reports the blocker without sending the write.

**Completion check.** A maintainer can start the pilot installation, observe a ticket, pause work, investigate an uncertain write, and restore progress. Verify the actual repository rules before enabling autonomous merge.

## Phase 6 · Pilot and evaluation

- Assess eligibility at intake for the first 20 eligible assignments. Record final merge, elapsed time, human code involvement, clarifications, approvals, takeovers, regressions, and model cost. Keep unconfirmed human involvement visible as unknown. Report redirected tickets, including multi-repository ones, separately so the eligibility filter is visible.
- Count an assignment toward the goal of 16 only after its PR merges and the team confirms nobody wrote code for it. Report what reviewers did with each PR. Keep takeovers, stalled tickets, and unknown outcomes in the denominator of 20.
- Prioritize the failure mode with the highest human cost before expanding scope.

**Completion check.** The pilot report accounts for all 20 assignments, their outcomes, and the main causes of intervention. Expansion follows the pilot evidence.

## Deferred until after the pilot

Each item below stays in the [system design](SYSTEM_DESIGN.md) as the target architecture. Build it when pilot evidence shows it is needed.

- Several required PRs per ticket, cross-repository dependency graphs, human-owned prerequisite PRs, stacked PRs, and replacing superseded PRs
- Merge-queue support and the custom merge dispatch rules beyond GitHub auto-merge
- The second coding agent adapter and switching agents between attempts
- Fake second trackers or code hosts, adapter swap tests, and the per-connection capability system. Keep `connection_id` on references so adding them later is additive.
- Scope revision history, approval binding to scope revisions and change digests, and reopened work generations
- Broader Slack support beyond ticket-linked mentions

## First implementation tickets

| Order | Ticket | Acceptance check |
| --- | --- | --- |
| 1 | Run the agent feasibility experiment on about 20 historical tickets | Pass rate, failure modes, and cost per ticket are recorded, and whether the repository requires human review is noted. |
| 2 | Bootstrap the Go module and PostgreSQL migration harness | Unit tests run locally. A disposable database applies migrations from a clean schema and reruns them as a no-op. |
| 3 | Verify and normalize a Linear delegation | A captured fixture is accepted after signature verification and mapped to the configured project. Invalid signatures, unknown workspaces, and sessions without an issue create no work and are logged. Linear's payload does not say whether a session came from a delegation or a mention, so intake decides that by reading the issue's current delegate. |
| 4 | Persist delegation and acknowledge immediately | Replaying one delivery concurrently yields one workflow, its conversation reference, and one acknowledgement. The acknowledgement is sent within ten seconds, and a failed one is retried from the job. |
| 5 | Recover a short job after restart | Expire a leased job, restart its executor, and observe completion without repeating a confirmed effect. |

Ticket 1 needs the pilot repository and an approved model account. Tickets 2–5 use sanitized fixtures and a disposable test database. Live intake needs the test Linear app and workspace. Phase 2 adds GitHub App credentials, the test repository, and the runner environment.
