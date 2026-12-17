# AI engineer · Final implementation plan

Build a Go service that takes a delegated Linear ticket through verified merge on GitHub. Start with durable intake, then run a known patch through the production dispatcher in a dedicated test repository. Add coding agents after the dispatcher can enforce pause, merge authority, and completion for that fixture. Open the team pilot after the multi-repository and recovery checks pass.

[System design](SYSTEM_DESIGN.md) · [Go repository layout](REPO_LAYOUT.md) · [Product decisions](PRODUCT_DECISIONS.md)

## Phase overview

| Phase | Deliverable | Completion check |
| --- | --- | --- |
| 0 | Go module, configuration, migrations, and test harness | The fixture and a fresh PostgreSQL test database can run the planned checks. |
| 1 | Durable Linear delegation and resumable jobs | Duplicate deliveries and a process restart preserve one workflow and one pending logical action. |
| 2 | One Linear ticket through one GitHub PR using a deterministic patch | The dispatcher enforces pause and merge conditions. Linear closes after GitHub confirms delivery of the accepted requirement. |
| 3 | One real isolated coding agent | The worker fixes a real bug, addresses a failed check and review feedback, and keeps evidence tied to the tested revision. |
| 4 | Approval, takeover, and several required PRs | Consequential changes require current approval, stale writes stop at dispatch, and all required PRs must merge. |
| 5 | Both worker adapters and a deployable pilot | A maintainer can run and pause a test installation, switch agents, and recover an interrupted workflow. |
| 6 | Twenty-ticket pilot | Report all 20 outcomes against the target of 16 confirmed merges without human code involvement. |

## Phase 0 · Bootstrap and verification environment

- Create the Go module and the `aier` command. Add separate `serve`, `worker`, and `migrate` modes as each needs an entry point. Configure the database URL and provider credentials through named environment variables or deployment secrets.
- Add versioned PostgreSQL migrations, a sanitized Linear Agent Session fixture, and a test harness that invokes the webhook handler in process. Reserve a disposable PostgreSQL database for migration and persistence tests.
- Document local setup, test commands, and how to reset the disposable database. Verify that the Go tests run with no external account credentials.

**Completion check.** A contributor can apply migrations to a fresh disposable database, rerun the migrator, and run the fixture-driven unit tests. Run persistence checks in CI or a development environment with PostgreSQL access.

## Phase 1 · Durable Linear intake

- Authenticate the raw Linear delivery before applying workflow logic. Accept Agent Session delegation events for the configured pilot project and record the provider delivery ID.
- Add `integration_connections`, `resource_references`, `deliveries`, `workflows`, `ticket_conversations`, `jobs`, and minimal `external_actions` records. Commit delivery processing and job creation together. Use a connection-scoped ticket reference as the workflow key. Map a Linear Agent Session to a ticket conversation.
- Start a prioritized acknowledgement job after the durable receipt. Use a fake Linear adapter for fixture tests. Track the acknowledgement as an external action and record the observed outcome.
- Add short PostgreSQL job leases and lease recovery. Enforce the database constraints that keep one workflow and one acknowledgement per relevant session even under concurrent delivery.
- Fetch the current delegate and project before authorizing work. Record eligibility at intake. Post the intended behavior, ask in Linear when an answer would change it, and route incidents or production operations to the team. For oversized work, propose a smaller scope for the owner to accept.
- Use the same application intake test with a fake second tracker that has different identifier formats and no native Agent Session. Verify that two connections can emit the same external issue or delivery ID and still create distinct records.

**Completion check.** Deliver the same signed event twice, simulate a crash after the receipt commits, and restart the worker. Observe one workflow and one logical acknowledgement. Test an expired lease, duplicate delivery, invalid signature, unauthorized project, and a second session for the same active ticket.

## Phase 2 · Real ticket-to-merge flow with a known patch

- Connect a dedicated test Linear project and GitHub App installation with one test repository. Confirm the pilot status mapping, relation-only PR links, and normal GitHub merge rules. Use an installed app identity for provider writes.
- Persist the current scope revision and its accepted requirements before creating PRs. For this fixture, map one requirement to one reserved change record. Publish the known patch on a stable branch and link the PR and its verification evidence in Linear.
- Implement a maintainer-operated pause before the first live merge. Persist installation and ticket control state. When claiming a mutation for dispatch, check the installation, ticket, scope, and control versions in the transaction that marks the action in flight. A pause invalidates pending work. Reconcile an in-flight request against the provider and record its outcome. Use this dispatcher for the live fixture.
- Authorize one open, agent-owned PR targeting the configured protected branch. Require the host operation to affect only that PR. A stacked PR waits while another open PR would be included. Reevaluate the target, prerequisites, head, and evidence after the lower PR merges. If the adapter cannot establish the operation's scope, surface a human merge blocker in Linear. [GitHub asynchronous merge](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request-asynchronously)
- Submit the verified head SHA. For direct merge, require GitHub to enforce up-to-date branches and required checks at merge time. For a merge queue, require CI to run the relevant verification on the combined merge-group revision. Preserve required reviews in both modes. Enable automatic merge only for modes demonstrated on the configured repository. [GitHub branch protection](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches), [GitHub merge queues](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue)
- Record each intended write before dispatch. On timeout or restart, probe for the reserved branch, PR, merge, or Linear update before retrying. Fetch current provider state after a missed event. Put provider-specific IDs, status mapping, and probes behind the adapter. Run the workflow against a second fake host with different IDs and with automatic merge disabled.
- Under the workflow lock, check that the current scope has at least one required PR, every accepted requirement maps to its required changes, and the host confirms all those changes merged. An unmapped requirement keeps the ticket open. For work requiring no code change, send the evidence to the owner for resolution. Record ordered actions to post the final evidence and then set Done. Recheck scope before each dispatch.

**Completion checks before adding a coding agent**

| Exercise | Required result |
| --- | --- |
| Delegate a real issue, clear a failing check or review blocker, and let the service finish the ticket. | GitHub confirms the merge and final evidence reaches Linear before Done. |
| Lose the PR creation response or suppress the merge webhook in separate recovery tests. | The dispatcher recovers the same PR after the timeout. Reconciliation detects the missed merge and finishes the ticket once. |
| Pause after planning a merge and restart the dispatcher before it claims the action. | The persisted pause prevents the provider call. Releasing the pause triggers a fresh evaluation. |
| Advance the target branch between the dispatcher's final read and merge. Exercise each enabled merge mode against its repository rules. | A stale direct merge is rejected. A queued merge must pass verification for the updated combined revision. Enqueueing leaves the issue open. |
| Stack the agent's PR above an open human-owned prerequisite. | The dispatcher sends no merge request for either PR. Once the human merges the prerequisite, the agent refreshes verification before requesting its own merge. |
| Add a second accepted requirement and delay creating its change record until after the first PR merges. | Linear stays open while the requirement has no mapped change. |

## Phase 3 · First real coding worker

- Implement the attempt contract and isolated runner using whichever of Claude Code or Codex the pilot team already has approved. Give each attempt approved repository snapshots, ticket context, recorded review or CI feedback, and budgets.
- Return a validated patch, input revisions, captured command results, and a handoff summary. Store private artifacts with integrity metadata. Keep integration write credentials with the Go control plane.
- Use CI failure or actionable review feedback to schedule a bounded next attempt. Update the same agent-managed branch and answer the original review thread with what changed and how it was verified.
- Separate temporary runner failure from a failing test. Resume from the published branch and persisted handoff. Pause at the ticket budget with a visible blocker.
- Run this phase on routine changes in the dedicated test repository. Surface consequential changes and evidence gaps for a decision. Before enabling agent pushes, verify the repository's CI can run proposed changes with limited credentials and route edits to privileged build configuration to maintainer review before publication.

**Completion check.** Fix a real test-repository bug, handle a failed check and a routine review comment, and merge the same PR. Kill an isolated attempt and resume from a fresh worker. Verify that code and evidence survive a control-plane restart and that the worker cannot use the app's integration credentials.

## Phase 4 · Approval, ownership, and multi-PR delivery

- Expose approval, agent selection, pause, resume, cancellation, and takeover in Linear. Check the current actor and scope for each command. On pause or takeover, advance the control version and post the suspension ID with the exact resume or handback command. Apply that command only if the ID still matches the current suspension and the actor is authorized. Deduplicate by source message. Reject a stale command even when its author still owns the ticket.
- Request explicit approval for breaking public APIs, access changes, migrations that transform or delete existing data, removal of user-facing behavior, repository-specific rules, and gaps in verification. Bind each decision to the request, scope revision, and affected changes. Refresh evidence after revision changes and request approval again when approved behavior changes materially.
- Extend the requirement mapping from Phase 2 across repositories. Track acyclic merge dependencies, including human-owned prerequisites and overlapping tickets. Report partial merges in Linear. Link a replacement PR to the same requirement and retain the superseded record. Removing a requirement needs an owner-approved scope revision.
- Reconcile writes already dispatched during pause or takeover. Report the observed provider outcome and resume only from the latest issue and PR state.

**Completion check.** Use a two-repository ticket with a human-owned prerequisite. Merge the first PR before the second requirement has a PR, then replace a closed PR for that requirement. Verify that Linear stays open until the replacement merges. Change an approved revision and exercise the evidence and approval checks. Pause, resume, then take over while a write is in flight. Deliver a delayed resume for the old pause and a late worker result. The takeover must remain active, the agent must send no new code writes, and Linear must report the in-flight outcome. Only an authorized handback for the current takeover can restart work.

## Phase 5 · Second adapter and pilot deployment

- Add the remaining Claude Code or Codex adapter. Run the same contract checks against both. Verify project defaults, explicit overrides, and switching the next attempt from the current branch and durable evidence.
- Deploy the webhook receiver, background worker, PostgreSQL, private artifacts, and separate runner in the approved pilot environment. Configure model access, repo permissions and CI triggers, allowed egress, budgets, retention, and a maintainer-controlled installation pause.
- Add operator visibility for acknowledgement delays, queue age, ambiguous writes, failed attempts, and model usage. Exercise backup and restore with read-only reconciliation before writes resume.
- If pilot decisions happen in Slack, add ticket-linked mentions and milestone updates. Record decisions affecting scope or acceptance in Linear. Keep approval authority and assignment in Linear.
- Verify that the same workflow can swap tracker, code-host, or messaging adapters independently in the contract suite. Revoke a connection with an outstanding action and confirm dispatch reports the blocker without sending the mutation. Record which capabilities are proven on the configured pilot connections.

**Completion check.** A maintainer can start the pilot installation, observe a ticket, pause work, investigate an ambiguous write, and restore progress. Both agents can finish a fixture ticket through the same workflow. Verify the actual repository rules before enabling autonomous merge.

## Phase 6 · Pilot and evaluation

- Assess eligibility at intake and retain it for the first 20 eligible assignments. Record final merge, elapsed time, human code involvement, clarifications, approvals, takeovers, and regressions. Keep unconfirmed human involvement visible as unknown.
- Count an assignment toward the target of 16 only after all required PRs merge and the team confirms that nobody wrote or inspected code for it. Keep takeovers, stalled tickets, and unknown outcomes in the denominator of 20. Review where human time went and which failure modes blocked eligible tickets.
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
