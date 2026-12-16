# AI engineer · Implementation plan

Build the ticket workflow in progressively wider end-to-end slices. The first deliverable proves durable intake. The pilot release proves that a delegated ticket can survive review, CI, interruptions, and multiple required PRs before Linear moves it to Done.

[System design](SYSTEM_DESIGN.md) · [Go repository layout](REPO_LAYOUT.md) · [Product decisions](PRODUCT_DECISIONS.md)

## Phase overview

| Phase | Deliverable | Completion check |
| --- | --- | --- |
| 0 | Go module, configuration, migrations, and test harness | The fixture and a fresh PostgreSQL test database can run the planned checks. |
| 1 | Durable Linear delegation and resumable jobs | Duplicate deliveries and a process restart preserve one workflow and one pending logical action. |
| 2 | One Linear ticket through one GitHub PR using a deterministic patch | One PR reaches actual merge and the Linear issue closes, including after a missed event or uncertain write. |
| 3 | One real isolated coding agent | The worker fixes a real bug, addresses a failed check and review feedback, and keeps evidence tied to the tested revision. |
| 4 | Approval, takeover, and several required PRs | Consequential changes require current approval, stale writes stop at dispatch, and all required PRs must merge. |
| 5 | Both worker adapters and a deployable pilot | A maintainer can run and pause a test installation, switch agents, and recover an interrupted workflow. |
| 6 | Twenty-ticket pilot | At least 16 eligible assignments merge without a human writing or inspecting code. |

## Phase 0 · Bootstrap and verification environment

- Create the Go module and the `aier` command. Add separate `serve`, `worker`, and `migrate` modes as each needs an entry point. Configure the database URL and provider credentials through named environment variables or deployment secrets.
- Add versioned PostgreSQL migrations, a sanitized Linear Agent Session fixture, and a test harness that invokes the webhook handler in process. Reserve a disposable PostgreSQL database for migration and persistence tests.
- Document local setup, test commands, and how to reset the disposable database. Verify that the Go tests run with no external account credentials.

**Completion check.** A contributor can apply and rerun migrations on a fresh test database and run the fixture-driven unit tests. The current workspace sandbox denied PostgreSQL's local socket bind, so run the database checks in CI or another environment that permits test database connections.

## Phase 1 · Durable Linear intake

- Authenticate the raw Linear delivery before applying workflow logic. Accept Agent Session delegation events for the configured pilot project and record the provider delivery ID.
- Add `integration_connections`, `resource_references`, `deliveries`, `workflows`, `ticket_conversations`, `jobs`, and minimal `external_actions` records. Commit delivery processing and job creation together. Use a connection-scoped ticket reference as the workflow key. Map a Linear Agent Session to a ticket conversation.
- Start a prioritized acknowledgement job after the durable receipt. Use a fake Linear adapter for fixture tests. Track the acknowledgement as an external action and record the observed outcome.
- Add short PostgreSQL job leases and lease recovery. Enforce the database constraints that keep one workflow and one acknowledgement per relevant session even under concurrent delivery.
- Use the same application intake test with a fake second tracker that has different identifier formats and no native Agent Session. Verify that two connections can emit the same external issue or delivery ID and still create distinct records.

**Completion check.** Deliver the same signed event twice, simulate a crash after the receipt commits, and restart the worker. Observe one workflow and one logical acknowledgement. Test an expired lease, duplicate delivery, invalid signature, unauthorized project, and a second session for the same active ticket.

## Phase 2 · Real ticket-to-merge flow with a known patch

- Connect a dedicated test Linear project and GitHub App installation with one test repository. Confirm the pilot status mapping, relation-only PR links, and normal GitHub merge rules. Use an installed app identity for provider writes.
- Read the current issue and persist accepted scope. Use a deterministic patch producer in the test harness, then publish an agent-managed branch and one required PR. Write the PR link and verification evidence to Linear.
- Observe GitHub PR, check, and review state. Keep the latest head and base tied to verification and merge policy. Record the intended write before dispatch and reconcile a provider result after timeout or restart.
- Verify the final GitHub merge and record ordered Linear actions to publish the summary and move the issue to Done. Exercise a manually cleared failing check or review blocker before automatic code follow-up exists.
- Put GitHub API types and revision/status mapping behind the code-host interface. Drive the same completion test using a fake host with different change IDs and review states. Verify that a host without a safe expected-revision merge exposes a human merge blocker, and the ticket closes only after a reliable merge observation.

**Completion check.** A real delegated issue reaches Done after observed merge. Lose the PR creation response and recover the same PR. Pause before merge dispatch and verify that the merge waits. If the test repository uses a merge queue, verify that enqueueing keeps the issue open.

## Phase 3 · First real coding worker

- Implement the attempt contract and isolated runner using whichever of Claude Code or Codex the pilot team already has approved. Give each attempt approved repository snapshots, ticket context, recorded review or CI feedback, and budgets.
- Return a validated patch, input revisions, captured command results, and a handoff summary. Store private artifacts with integrity metadata. Keep integration write credentials with the Go control plane.
- Use CI failure or actionable review feedback to schedule a bounded next attempt. Update the same agent-managed branch and answer the original review thread with what changed and how it was verified.
- Separate temporary runner failure from a failing test. Resume from the published branch and persisted handoff. Pause at the ticket budget with a visible blocker.

**Completion check.** Fix a real test-repository bug, handle a failed check and a routine review comment, and merge the same PR. Kill an isolated attempt and resume from a fresh worker. Verify that code and evidence survive a control-plane restart and that the worker cannot use the app's integration credentials.

## Phase 4 · Approval, ownership, and multi-PR delivery

- Add explicit Linear controls for approval, agent selection, pause, resume, cancellation, and takeover. Authorize each command using the current actor and scope. Use control versions to invalidate pending actions and late worker results.
- Record approvals against a specific request and scope. Reevaluate approval and evidence when a PR head or accepted scope changes. Preserve GitHub's required checks and reviews for every merge.
- Track a required PR set and acyclic dependencies across connected repositories. Observe human-owned prerequisite PRs. Support approved scope changes and replacements for closed or superseded PRs. Report partial merges in Linear and keep the ticket open.
- Reconcile writes already dispatched during pause or takeover. Report the observed provider outcome and resume only from the latest issue and PR state.

**Completion check.** Use a two-repository ticket with a human-owned prerequisite. Demonstrate a stale approval, a branch update after verification, a partial merge, and a takeover with an in-flight action. Verify that a late worker result cannot publish and the ticket closes only after all required merges.

## Phase 5 · Second adapter and pilot deployment

- Add the remaining Claude Code or Codex adapter. Run the same contract checks against both. Verify project defaults, explicit overrides, and switching the next attempt from the current branch and durable evidence.
- Deploy the webhook receiver, background worker, PostgreSQL, private artifacts, and separate runner in the approved pilot environment. Configure model access, repo permissions and CI triggers, allowed egress, budgets, retention, and a maintainer-controlled installation pause.
- Add operator visibility for acknowledgement delays, queue age, ambiguous writes, failed attempts, and model usage. Exercise backup and restore with read-only reconciliation before writes resume.
- If pilot decisions happen in Slack, add ticket-linked mentions and milestone updates. Record decisions affecting scope or acceptance in Linear. Keep approval authority and assignment in Linear.
- Verify that the same workflow can swap tracker, code-host, or messaging adapters independently in the contract suite. Revoke a connection with an outstanding action and confirm dispatch reports the blocker without sending the mutation. Record which capabilities are proven on the configured pilot connections.

**Completion check.** A maintainer can start the pilot installation, observe a ticket, pause work, investigate an ambiguous write, and restore progress. Both agents can finish a fixture ticket through the same workflow. Verify the actual repository rules before enabling autonomous merge.

## Phase 6 · Pilot and evaluation

- Assess eligibility at intake and retain it for the first 20 eligible assignments. Record final merge, elapsed time, human code involvement, clarifications, approvals, takeovers, and regressions. Keep unconfirmed human involvement visible as unknown.
- Evaluate the confirmed target of 16 completions without human code involvement. Review where human time went and which failure modes blocked eligible tickets.
- Prioritize the failure mode with the highest human cost before expanding to larger multi-step features.

**Completion check.** The pilot report accounts for all 20 assignments, their outcomes, and the primary causes of intervention. Release expansion follows the pilot evidence.

## First implementation tickets

| Order | Ticket | Acceptance check |
| --- | --- | --- |
| 1 | Bootstrap the Go module and PostgreSQL migration harness | Unit tests run locally. A disposable PostgreSQL database can apply migrations from a clean schema with connection-scoped resource references. |
| 2 | Verify and normalize a Linear delegation | A captured fixture is accepted after signature verification and mapped to the configured project. Invalid signatures, uninstalled workspaces, and unrelated mentions produce no work. |
| 3 | Persist delegation and enqueue acknowledgement atomically | Replay one delivery concurrently and simulate rollback. The committed result contains one workflow, its conversation reference, and its logical acknowledgement job. A different connection can safely reuse the same external IDs. |
| 4 | Recover a short job after restart | Expire a leased job, restart its executor, and observe completion without repeating a confirmed effect. |
| 5 | Exercise live intake on a test Linear issue | The installed agent acknowledges a test issue and routes any follow-up to the same workflow. |

Tickets 1–4 can use sanitized fixtures and an approved test database. Ticket 5 needs the test Linear app and workspace configuration. Phase 2 adds GitHub App credentials and the test repository. Phase 3 adds one approved model account and runner environment.
