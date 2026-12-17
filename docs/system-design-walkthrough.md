# Design an AI engineer that owns a ticket through merge

> A teammate delegates a Linear issue on Monday. On Tuesday, GitHub reports a failing check. On Wednesday, the reviewer asks for a change. What has to survive those three days for the teammate to trust the agent with the merge?

The **Go control plane** owns the ticket. It records what the team asked for, what has happened, and which action is authorized next. A **coding agent** does one bounded piece of work in a disposable environment. GitHub decides whether a pull request (PR) has merged. Keeping those responsibilities separate lets the system wait overnight or restart a server without losing the team's decisions.

This walkthrough describes the planned pilot: one team, one repository, one PR per ticket, and one approved coding agent. It follows the requirements-to-deep-dives structure of a system design interview. [Hello Interview delivery framework](https://www.hellointerview.com/learn/system-design/in-a-hurry/delivery)

## 1. What are we designing?

Imagine a ticket that says **“Remember the table sort order when I reopen the app.”** The agent asks whether the order should follow the user across devices. The owner answers that this browser is enough. The change now fits in the web app repository, delivered by one PR. Had the owner said “across devices”, the work would also need the settings API repository, and the pilot would redirect the ticket with an explanation.

| Requirement | What the teammate should experience |
| --- | --- |
| Delegate and steer work | Assign the issue in the pilot project, see the intended behavior, answer questions, and pause, cancel, or take over from Linear. |
| Deliver a verifiable change | See the PR, the acceptance criteria, and evidence. The agent follows CI failures and review feedback on the same branch. Consequential changes require an authorized Linear decision. |
| Track the ticket | See whether the PR has merged, who needs to act, and why the issue is still open. The workflow ends at verified merge. The team owns rollout. |

**Design constraints.** The system must acknowledge assignments promptly, survive duplicate or missing notifications, prevent stale work from publishing, and keep integration credentials outside coding jobs. Independent tickets can run concurrently. A ticket waiting for a reviewer should consume a database row and occasional provider reads. Its coding process can exit.

**Scale.** The pilot covers one team and its first 20 eligible assignments. That defines a sample size. To size the runner pool, estimate tickets per hour × attempts per ticket × hours per attempt. For example, two tickets per hour × two attempts × half an hour gives two occupied runners on average, before bursts. These numbers illustrate the calculation. The Phase 0 experiment measures real attempt duration and cost before concurrency is set.

## 2. What has to survive a restart?

| Entity | What it means for the sort-order ticket |
| --- | --- |
| Installation and connection | The pilot team authorizes one Linear project and the web repository. Provider identifiers are scoped to their connection so another account or provider can be added later without key collisions. |
| Workflow and conversation | The Linear issue anchors one workflow. Several Agent Sessions can carry conversations about it. |
| Accepted scope and required change | The workflow records the accepted criteria with a scope version, and one required change for the web PR. The change record exists before GitHub assigns a PR number. |
| Attempt and evidence | One run receives the exact repository revision and returns a patch with test results for the proposed change. PostgreSQL holds metadata and digests. Private artifact storage holds patch bytes, logs, and demos. |
| Approval and blocker | An approval records who approved which request for which PR head. A blocker records what must happen next, such as a reviewer responding. |
| Delivery, job, and external action | A delivery records what arrived. A job is a resumable unit of work. An external action records the intended effect of a provider call and what the provider actually did. |

Three values answer different questions. The **scope version** tells us what to deliver. The **control version** tells us whether authority to work has changed since scheduling. A **commit SHA** identifies the code we tested. A patch can pass its tests against the right commit and still arrive after the owner has taken over.

## 3. Where does information enter the system?

| Interface | Contract |
| --- | --- |
| `POST /webhooks/linear` | Authenticate the raw delivery, validate the connection, and durably record it with its follow-up work before returning success. A mention can open a conversation. Starting work requires current delegation in the authorized project. |
| `POST /webhooks/github` | Record a PR, review, check, or installation event. Schedule a read of current GitHub state so a delayed event cannot authorize a merge using old facts. |
| `POST /internal/attempts/{id}/result` | An authenticated runner returns an attempt-scoped artifact manifest. Repeated callbacks reuse the recorded result. Publication gets a separate authority check. |
| Provider writes | The dispatcher sends Linear updates, publishes the agent branch, replies to reviews, and enables or disables auto-merge through the configured connection. It records the intended effect before making the call. |

There are two clocks at intake. Linear expects the HTTP reply within five seconds and an activity or external URL update within ten seconds of session creation. The first acknowledges durable receipt. The second tells the teammate the agent is present. Waiting for a background worker to poll could miss ten seconds, so the receiver acknowledges the session right after the receipt commits. A persisted job retries the acknowledgement if that call fails. [Linear Agent Sessions](https://linear.app/developers/agent-interaction)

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
    I -->|Immediate acknowledgement| L
    P -->|Due jobs and saved state| W
    W -->|Decisions and planned actions| P
    P -->|Authorized work to claim| D
    D -->|Record outcome| P
    D -->|Status and questions| L
    D -->|Publish and auto-merge| G
    D -->|Scoped attempt| R[Isolated runner]
    R -->|Patch and evidence| A[(Private artifacts)]
    R -->|Result reference| I
    R -->|Bounded model access| M[Model endpoint]
```

The receiver and background processes share one Go codebase. The workflow worker reads current provider facts, decides the next step, and commits it with the next job or action. The dispatcher checks authority again as it claims that action. PostgreSQL can commit the ticket transition and its follow-up work together. That removes a failure window where the process could save “ready for review” and crash before scheduling the PR update.

The runner is a separate deployment because it executes repository code. It receives an approved checkout, context, test commands, and a budget. The control plane holds the installation credentials and validates the returned patch, repository, paths, digest, and expected revision before publication. Publishing itself can trigger CI, so the pilot also needs a CI environment suitable for proposed code and maintainer review for edits to privileged build configuration. [Execution trust design](../SYSTEM_DESIGN.md#6-worker-contract-and-execution-trust)

Linear and GitHub sit behind small adapters. The workflow can ask whether the required change merged without knowing GitHub's payload format. GitHub's own auto-merge enforces the repository's review, check, and up-to-date rules, so the service does not reimplement them. If the pilot uses Slack, linked threads carry questions and milestones. Scope decisions are recorded in Linear.

## 5. Follow the sort-order ticket

1. **Accept the assignment.** The receiver records the signed delivery, workflow, and acknowledgement job in one transaction and acknowledges the session. The worker reads the current delegate and project and asks whether the preference should follow the user across devices. Once the owner answers, it records the accepted criteria and posts the intended behavior.
2. **Run and publish.** The runner receives the pinned revision and checks that reopening the table restores the selected sort. It returns a patch, the tested revision, and captured results. The dispatcher verifies the target and publishes the agent-managed branch and PR. Linear gets the PR link and evidence.
3. **Handle feedback.** A reviewer asks what happens when the saved column has been removed. The worker fetches the current thread and head, then schedules another bounded attempt. The agent adds the agreed fallback and test on the same branch and replies in the original thread. If the answer would change accepted behavior, the worker asks the owner in Linear first.
4. **Merge.** The new head is verified, and no approval is needed for this routine change. The dispatcher enables auto-merge with that head SHA. GitHub merges once the review and required checks pass. The worker can exit and wait for a webhook or scheduled reconciliation.
5. **Close visibly.** After GitHub confirms the merge, the worker locks the workflow and checks the current scope. It records two ordered actions, first posting final evidence and then moving Linear to Done. A restart between those actions resumes from the confirmed summary.

## 6. Interview deep dives

### GitHub created the PR, but the response was lost. What happens next?

Suppose GitHub creates web PR 42 and the dispatcher crashes before saving its number. PostgreSQL still holds the intended action, reserved branch, and target base. On recovery the dispatcher looks for that PR, records 42, and continues. If the provider cannot establish the outcome, the action stays pending reconciliation or operator review. Blindly repeating the request could create a second visible effect.

A short database lease lets another worker reclaim an abandoned job. An owner and lease token prevent an old worker from recording a newer worker's result. The lease covers local coordination. Recovering a remote effect still requires a provider read. Periodic reconciliation uses the same approach to discover a merge whose webhook never arrived.

### The tests were green yesterday. Can it merge today?

The **head** is the candidate commit. The **base** is the branch it will join. A passing test for yesterday's pair becomes insufficient if either side changes. Before enabling auto-merge, the service checks the current scope and control versions, PR ownership, evidence for the exact head, and any required approval for that head. It passes the expected head SHA, so GitHub refuses if the head has moved. GitHub then enforces up-to-date branches, required checks, and reviews at merge time. If someone pushes to the PR after auto-merge is on, the service sees an unverified head, disables auto-merge, and verifies again. [GitHub auto-merge](https://docs.github.com/en/pull-requests/collaborating-with-pull-requests/incorporating-changes-from-a-pull-request/automatically-merging-a-pull-request) · [Pilot merge acceptance checks](../IMPLEMENTATION_PLAN.md#phase-2--one-ticket-through-one-agent-pr-to-merge)

Product approval answers another question. If a change removes user-facing behavior, alters access, breaks a public API, transforms or deletes existing data, or leaves an important verification gap, the designated person decides in Linear against specific evidence. Repository-specific rules can also require a decision. The approval covers one PR head. Any new push needs fresh evidence and a new approval. GitHub still enforces its reviews and CI.

### What if the owner takes over while the agent is working?

Takeover increments the control version, disables auto-merge on the agent's PR, and requests cancellation of the runner. A patch returned under the old version can be recorded for audit. The dispatcher rejects publication. A handback must reference the current suspension and come from an authorized actor. This prevents a delayed resume from an earlier pause from restarting the ticket.

GitHub may still merge in the moment between the takeover and the disable call. The service observes the merge and tells the owner what happened. On handback, it reloads the latest issue and PR state and re-enables auto-merge only after verifying the current head.

### How would we know the pilot works?

A maintainer needs to distinguish “waiting on a person” from “the worker stopped.” Persist the reason and clearing condition for each blocker. Measure acknowledgement latency, age of ready jobs, uncertain writes, runner failures, model usage, and time to merge. Bound retries and attempt budgets. After restoring PostgreSQL, reconcile active PRs, branches, and pending actions in read-only mode before enabling writes.

Phase 0 runs the agent on about 20 historical tickets before any service code exists, and settles whether the repository's required reviews fit the pilot metric. Phase 1 proves intake survives a restart. Phase 2 drives one agent PR through auto-merge and completion, with a deterministic runner in tests so merge failures can be diagnosed independently of model output. Phases 3–5 add review follow-through, approvals and takeover, and deployment. Phase 6 measures the first 20 eligible assignments against the target of 16 merges without human code involvement, using the metric decided in Phase 0. Multi-repository tickets, merge queues, and a second agent wait for that evidence. [Final implementation plan](../IMPLEMENTATION_PLAN.md)

**Try the design on one last case.** The agent's PR has auto-merge enabled. The owner takes over, and a second later GitHub reports the PR merged. What should Linear show? The owner is in control, the PR merged before the takeover took effect, and no further agent writes will happen. Those three facts can all be true at once.
