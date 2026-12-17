# Design an AI engineer that owns a ticket through merge

> A teammate delegates a Linear issue on Monday. On Tuesday, GitHub reports a failing check. On Wednesday, the reviewer asks for a change. What has to survive those three days for the teammate to trust the agent with the merge?

The **Go control plane** owns the ticket. It records what the team asked for, what has happened, and which action is authorized next. A **coding agent** does one bounded piece of work in a disposable environment. GitHub decides whether a pull request (PR) has merged. Keeping those responsibilities separate lets the system wait overnight, switch from Claude Code to Codex, or restart a server without losing the team's decisions.

This walkthrough describes the planned pilot. It follows the requirements-to-deep-dives structure of a system design interview. [Hello Interview delivery framework](https://www.hellointerview.com/learn/system-design/in-a-hurry/delivery)

## 1. What are we designing?

Imagine a ticket that says **“Remember the table sort order when I reopen the app.”** After a clarification, the owner confirms two requirements. The settings API must save the preference per user, and the web app must restore it when the table opens. A teammate already has a PR for the API. The agent will deliver the web change. One ticket now depends on two repositories and two people’s decisions about when code can merge.

| Requirement | What the teammate should experience |
| --- | --- |
| Delegate and steer work | Assign the issue in the pilot project, see the intended behavior, answer questions, and pause, cancel, or take over from Linear. |
| Deliver a verifiable change | See the PR, the acceptance criteria, and evidence. The agent follows CI failures and review feedback on the same branch. Consequential changes require an authorized Linear decision. |
| Track the whole ticket | See which required PRs have merged, who owns the remaining work, and why the issue is still open. The workflow ends at verified merge. The team owns rollout. |

**Design constraints.** The system must acknowledge assignments promptly, survive duplicate or missing notifications, prevent stale work from publishing, and keep integration credentials outside coding jobs. Independent tickets can run concurrently. A ticket waiting for a reviewer should consume a database row and occasional provider reads. Its coding process can exit.

**Scale.** The pilot covers one team and its first 20 eligible assignments. That defines a sample size. To size the runner pool, estimate tickets per hour × attempts per ticket × hours per attempt. For example, two tickets per hour × two attempts × half an hour gives two occupied runners on average, before bursts. These numbers illustrate the calculation. Measure actual attempt duration, queue age, and provider throttling before setting concurrency.

## 2. What has to survive a restart?

| Entity | What it means for the sort-order ticket |
| --- | --- |
| Installation and connection | The pilot team authorizes one Linear project and specific GitHub repositories. Provider identifiers are scoped to their connection so two accounts can safely use the same ID. |
| Workflow and conversation | The Linear issue anchors one workflow. Several Agent Sessions can carry conversations about it. Reopening and explicitly redelegating the issue starts a new generation with its own history. |
| Scope revision and required change | The accepted scope records the API and web requirements before either PR needs to exist. Each requirement maps to the changes that deliver it. Each change has an owner, repository, revision, and merge state. The web PR depends on the API PR. |
| Attempt and evidence | One run receives exact repository revisions and returns a patch with test results for the proposed change. PostgreSQL holds metadata and digests. Private artifact storage holds patch bytes, logs, and demos. |
| Approval and blocker | A decision records who approved which request, scope, and change. A blocker records what must happen next, such as the API author merging their PR. |
| Delivery, job, and external action | A delivery records what arrived. A job is a resumable unit of work. An external action records the intended effect of a provider call and what the provider actually did. |

Three values answer different questions. The **scope revision** tells us what to deliver. The **control version** tells us whether authority to work has changed since scheduling. A **commit SHA** identifies the code we tested. A patch can pass its tests against the right commit and still arrive after the owner has taken over.

## 3. Where does information enter the system?

| Interface | Contract |
| --- | --- |
| `POST /webhooks/linear` | Authenticate the raw delivery, validate the connection, and durably record it with its follow-up work before returning success. A mention can open a conversation. Starting work requires current delegation in the authorized project. |
| `POST /webhooks/github` | Record a PR, review, check, or installation event. Schedule a read of current GitHub state so a delayed event cannot authorize a merge using old facts. |
| `POST /internal/attempts/{id}/result` | An authenticated runner returns an attempt-scoped artifact manifest. Repeated callbacks reuse the recorded result. Publication gets a separate authority check. |
| Provider writes | The dispatcher sends Linear updates, publishes agent-managed branches, replies to reviews, and requests merges through the configured connection. It records the intended effect before making the call. |

There are two clocks at intake. Linear expects the HTTP reply within five seconds and an activity or external URL update within ten seconds of session creation. The first acknowledges durable receipt. The second tells the teammate the agent is present. A prioritized acknowledgement job handles the second while slower repository and model work waits. [Linear Agent Sessions](https://linear.app/developers/agent-interaction)

## 4. What goes on the whiteboard?

```mermaid
flowchart LR
    L[Linear] -->|Delegation and decisions| I
    G[GitHub] -->|PR and CI events| I
    subgraph Go["Go control plane"]
        I[Webhook receiver]
        W[Workflow worker]
        D[Action dispatcher]
    end
    I -->|Receipt and job| P[(PostgreSQL)]
    P -->|Due jobs and saved state| W
    W -->|Decisions and planned actions| P
    P -->|Authorized work to claim| D
    D -->|Record outcome| P
    D -->|Status and questions| L
    D -->|Publish and merge| G
    D -->|Scoped attempt| R[Isolated runner]
    R -->|Patch and evidence| A[(Private artifacts)]
    R -->|Result reference| I
    R -->|Bounded model access| M[Model endpoint]
```

The receiver and background processes share one Go codebase. The workflow worker reads current provider facts, decides the next step, and commits it with the next job or action. The dispatcher checks authority again as it claims that action. PostgreSQL can commit the ticket transition and its follow-up work together. That removes a failure window where the process could save “ready for review” and crash before scheduling the PR update.

The runner is a separate deployment because it executes repository code. It receives approved checkouts, context, test commands, and a budget. The control plane holds the installation credentials and validates the returned patch, repository, paths, digest, and expected revision before publication. Publishing itself can trigger CI, so the pilot also needs a CI environment suitable for proposed code and maintainer review for edits to privileged build configuration. [Execution trust design](../SYSTEM_DESIGN.md#6-worker-contract-and-execution-trust)

Linear and GitHub sit behind tracker and code-host adapters. The workflow can ask whether a required change merged without knowing a provider's payload format. Each connection advertises the operations its account and repository rules support. A host that can reliably report merges but cannot safely request one can support a human merge followed by automatic observation. If the pilot uses Slack, linked threads carry questions and milestones. Scope decisions are recorded in Linear.

## 5. Follow the sort-order ticket

1. **Accept the assignment.** The receiver records the signed delivery and acknowledgement job in one transaction. The worker reads the current delegate and project, acknowledges the session, and asks whether the preference should follow the user across devices. Once the owner answers, it records the two requirements and posts the intended behavior.
2. **Plan both changes.** The owner identifies the human-owned API PR as required. The workflow links it and reserves a change record for the web PR. The API PR can merge today while the web requirement still has no PR. That requirement keeps the ticket open.
3. **Run and publish.** The runner receives pinned revisions and checks that reopening the table restores the selected sort. It returns a patch, the tested revisions, and captured results. The dispatcher verifies the target and publishes the agent-managed branch. Linear gets the PR link and evidence.
4. **Handle feedback.** A reviewer asks what happens when the saved column has been removed. The worker fetches the current thread and head, then schedules another bounded attempt. The agent adds the agreed fallback and test on the same branch and replies in the original thread. If the answer would change accepted behavior, the worker asks the owner in Linear first.
5. **Merge in order.** The human merges the API PR. The workflow observes it, refreshes verification for the web change against the new dependency, and checks the web repository's merge rules. A queue acknowledgement leaves the web PR pending. The worker can exit and wait for a webhook or scheduled reconciliation.
6. **Close visibly.** After GitHub confirms the web merge, the worker locks the workflow and checks the current scope. Both requirements have mapped, merged changes. It records two ordered actions, first posting final evidence and then moving Linear to Done. A restart between those actions resumes from the confirmed summary.

## 6. Interview deep dives

### GitHub created the PR, but the response was lost. What happens next?

Suppose GitHub creates web PR 42 and the dispatcher crashes before saving its number. PostgreSQL still holds the intended action, reserved branch, and target base. On recovery the dispatcher looks for that PR, records 42, and continues. If the provider cannot establish the outcome, the action stays pending reconciliation or operator review. Blindly repeating the request could create a second visible effect.

A short database lease lets another worker reclaim an abandoned job. An owner and lease token prevent an old worker from recording a newer worker's result. The lease covers local coordination. Recovering a remote effect still requires a provider read. Periodic reconciliation uses the same approach to discover a merge whose webhook never arrived.

### The tests were green yesterday. Can it merge today?

The **head** is the candidate commit. The **base** is the branch it will join. A passing test for yesterday's pair becomes insufficient if either side changes. At dispatch, the service checks the current scope and control versions, PR ownership, merged prerequisites, evidence, approvals, and repository rules. It submits the expected head SHA. For direct merge, the host must enforce an up-to-date branch and required checks. A merge queue must run the relevant checks on the combined revision. The operation must affect only the authorized PR. A stack that would also merge another open PR waits. [GitHub merge API](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request-asynchronously) · [Pilot merge acceptance checks](../IMPLEMENTATION_PLAN.md#phase-2--real-ticket-to-merge-flow-with-a-known-patch)

Product approval answers another question. If a change removes user-facing behavior, alters access, breaks a public API, transforms or deletes existing data, or leaves an important verification gap, the designated person decides in Linear against specific evidence. Repository-specific rules can also require a decision. A material change to approved behavior requires fresh approval. GitHub still enforces its reviews and CI.

### What if the owner takes over while the agent is working?

Takeover increments the control version and requests cancellation of the runner. A patch returned under the old version can be recorded for audit. The dispatcher rejects publication. A handback must reference the current suspension and come from an authorized actor. This prevents a delayed resume from an earlier pause from restarting the ticket.

An already dispatched request has a different outcome. GitHub may still merge an enqueued PR after the takeover. The service observes it, attempts cancellation where the connection supports it, and tells the owner what happened. Across repositories, each merge takes effect independently. If the API merged and the web PR stalls, the ticket shows a partial delivery. Replacing a closed web PR preserves its requirement. Dropping that requirement needs the owner's approval.

### How would we know the pilot works?

A maintainer needs to distinguish “waiting on a person” from “the worker stopped.” Persist the reason and clearing condition for each blocker. Measure acknowledgement latency, age of ready jobs, uncertain writes, runner failures, model usage, and time to merge. Bound retries and attempt budgets. After restoring PostgreSQL, reconcile active PRs, refs, and pending actions in read-only mode before enabling writes.

Phase 0 supplies the Go module, migration harness, disposable PostgreSQL checks, and sanitized fixture. Phase 1 proves intake survives a restart. Phase 2 drives a known patch through the real dispatcher so a failed merge test can be diagnosed independently of model output. Phases 3–5 add isolated coding, review follow-through, takeover, multiple PRs, the second adapter, and deployment. Phase 6 measures the first 20 eligible assignments. Success is at least 16 verified completions without a human writing or inspecting code. Clarifications and product approvals are tracked separately. [Final implementation plan](../IMPLEMENTATION_PLAN.md)

**Try the design on one last case.** The database says the API PR merged. The web PR is queued. The owner has just taken over. What should Linear show? The answer is an open ticket with the API delivered, the web merge pending observation, and the owner in control. Those three facts can all be true at once.
