# AI engineer · Technical system design

A Go application owns delegated tickets through review, CI, and verified merge. It runs one approved coding agent, Claude Code or Codex, in isolated workers and stores progress in PostgreSQL. Linear and GitHub are the ticket tracker and code host for the pilot. Slack is an optional messaging adapter. A ticket can wait days for a person or provider without keeping a coding worker running.

This document is the final design for the pilot. [Section 9](#9-post-pilot-extensions) records the target architecture for multi-repository work, more providers, and a second agent, which waits for pilot evidence.

[Interview walkthrough](docs/system-design-walkthrough.md) · [Product decisions](PRODUCT_DECISIONS.md) · [Domain glossary](CONTEXT.md) · [Editable Excalidraw board](docs/diagrams/ai-engineer-system.excalidraw) · [Implementation plan](IMPLEMENTATION_PLAN.md) · [Go repository layout](REPO_LAYOUT.md)

## Scope and assumptions

The pilot serves one team and one connected repository. Each ticket it owns is a small bug or feature delivered by one agent-owned pull request (PR). A ticket that needs more repositories or PRs is redirected at intake and counted in the pilot report. Assignment, clarification, approvals, and workflow control happen in Linear. GitHub is where code and review live. Slack is conditional on how the pilot team makes decisions. The workflow ends at merge. Production rollout and immediate incident handling stay with the team.

Go, PostgreSQL, isolated agent workers, and GitHub-enforced merge rules are confirmed. A feasibility experiment selects the agent before service code is written ([Phase 0](IMPLEMENTATION_PLAN.md#phase-0--agent-feasibility-and-pilot-decisions)). The cloud, runner platform, provider credentials, resource budgets, and retention periods depend on the pilot environment.

## Diagram viewer

The Mermaid sources match this document. The Excalidraw board still shows the earlier multi-repository design and has not been redrawn for the pilot. To import a Mermaid source into Excalidraw, copy its `.mmd` contents into **Mermaid to Excalidraw**. [Excalidraw Mermaid import](https://plus.excalidraw.com/docs/mermaid-to-excalidraw)

| View | Mermaid source |
| --- | --- |
| System architecture and trust boundaries | [architecture.mmd](docs/diagrams/architecture.mmd) |
| Delegation through review and merge | [ticket-sequence.mmd](docs/diagrams/ticket-sequence.mmd) |
| Workflow lifecycle and human control | [workflow-state.mmd](docs/diagrams/workflow-state.mmd) |
| Merge authorization and completion | [merge-gate.mmd](docs/diagrams/merge-gate.mmd) |
| Durable data relationships | [data-model.mmd](docs/diagrams/data-model.mmd) |

## 1. Architecture

```mermaid
flowchart LR
    Linear["Linear<br/>ticket tracker"]
    GitHub["GitHub<br/>code host"]
    Slack["Slack<br/>if needed in the pilot"]

    subgraph Control["Go control plane"]
        Ingress["Webhook receiver"]
        Orchestrator["Ticket orchestrator"]
        Dispatcher["Action dispatcher<br/>and reconciler"]
    end

    DB[("PostgreSQL<br/>Workflow, jobs, and action log")]
    Artifacts[("Private artifact storage<br/>Patches, logs, and demos")]
    subgraph Execution["Isolated execution environment"]
        Runner["Runner supervisor"]
        Job["Ephemeral coding attempt<br/>approved agent CLI"]
    end
    Models["Approved model endpoints<br/>and dependency registries"]
    Secrets["Connection configuration<br/>and credential references"]

    Linear --> Ingress
    GitHub --> Ingress
    Slack -.-> Ingress
    Ingress -->|Persist delivery and jobs| DB
    Ingress -->|Immediate session acknowledgement| Linear
    Orchestrator <-->|Apply transition and schedule work| DB
    Dispatcher <-->|Claim and reconcile actions| DB
    Dispatcher -->|Questions, approvals, and status| Linear
    Dispatcher -->|Branches, replies, and auto-merge| GitHub
    Dispatcher -.-> Slack
    Dispatcher -->|Scoped attempt launch| Runner
    Runner -->|Run agent CLI| Job
    Job -->|Restricted egress| Models
    Runner <-->|Attempt inputs and outputs| Artifacts
    Runner -->|Attempt result reference| Ingress
    Secrets -->|Scoped connections| Dispatcher
```

| System | Authority |
| --- | --- |
| Linear | Current ticket, human ownership, ticket conversations, product decisions, and visible workflow status |
| GitHub | Repository refs, PR head and base, reviews, required checks, branch rules, auto-merge state, and actual merge state |
| Slack | Linked conversations, mentions, and milestone delivery. Linear supplies workflow authority. |
| PostgreSQL | Accepted scope, workflow control, outstanding blockers, job leases, attempted writes, effective approvals, and the ticket-to-PR relationship |
| Isolated runner | Temporary checkouts and observations from a particular coding attempt |
| Private artifact storage | Patches, test output, and optional demo files with integrity metadata and retention rules |

One Go application deploys a public webhook receiver and private background processes. Its Go packages own ticket transitions, provider communication, and dispatch. The separately deployed runner receives a scoped attempt. PostgreSQL and provider credentials stay in the control plane. Runner results reach an authenticated private callback or are polled by the dispatcher.

### Go packages

| Package | Interface | Behavior kept inside |
| --- | --- | --- |
| `workflow` | Apply a verified event or current provider observation to a ticket and return the next durable work | Eligibility, scope, blockers, active control, merge authorization, and completion rules |
| `store` | Commit a transition with jobs and actions, claim leased work, and record outcomes | All SQL, transactions, idempotency keys, concurrency constraints, and lease recovery |
| `integrations` | Resolve a configured connection by resource or ingress route | Connection lookup and resource scope checks |
| `integrations/linear`, `integrations/github`, `integrations/slack` | Implement the operations their callers need | Provider authentication, payloads, event normalization, status mapping, pagination, API errors, and uncertain-write probes. Adapters open no database transactions. |
| `execution` | Start, observe, or cancel a bounded attempt | Runner allocation, the approved CLI adapter, artifact manifests, and outcome normalization |
| `dispatch` | Execute or reconcile one recorded action | Current authority checks, external action idempotency, timeout classification, and provider backoff |

Keep provider payloads and agent output formats behind their adapters. The workflow consumes typed facts such as `TicketAssigned`, `ChangeRequestObserved`, `ApprovalRecorded`, and `AttemptFinished`. Keep accepted scope and authorization in Go. The webhook receiver and background processes share this code and deploy from the same versioned build.

### Integration seams

Define small, typed Go interfaces near their callers at the ingress, application, and dispatch seams, and wire the Linear and GitHub adapters in `cmd/aier`. The workflow owns lifecycle, scope, and authorization. It handles domain events and requests typed operations by role and resource.

| Role | Pilot operations |
| --- | --- |
| Ticket tracker (Linear) | Read ticket, delegate, project, and comments. Receive Agent Session events and commands. Acknowledge sessions, post activities and summaries, and set the configured status. |
| Code host (GitHub) | Resolve repository and revision. Push the agent branch and open the PR. Observe reviews, checks, auto-merge state, and actual merge. Reply in review threads. Enable and disable auto-merge for an expected head SHA. |
| Messaging (Slack, optional) | Receive tagged messages in ticket-linked threads and post requested milestones. Scope-changing decisions are recorded in Linear. |

- **Scope each connection.** A connection records provider, role, remote account, credential reference, and allowed projects or repositories. Bind each tracked ticket to its Linear connection and the pilot repository to its GitHub connection. Resolve dispatch targets from those bindings.
- **Use opaque, connection-scoped IDs.** A reference is `connection_id`, resource kind, and the provider's stable external ID as text. Keep labels, URLs, status names, and payloads in adapter data. A PR number or human-readable issue key is never a workflow primary key. This keeps a second provider or account additive later ([section 9](#9-post-pilot-extensions)).
- **Keep actor identity provider-specific.** Never match people across platforms by display name or email.

### Transport interfaces

| Interface | Caller and authentication | Contract |
| --- | --- | --- |
| `POST /webhooks/linear` | Linear, with signed raw delivery and a configured workspace | Persist a supported delivery before responding. For a new Agent Session, acknowledge it right after the receipt commits. A persisted job retries a failed acknowledgement. |
| `POST /webhooks/github` | GitHub App, with signed raw delivery and a configured installation | Persist a supported review, check, PR, or installation event, then schedule reconciliation for the affected workflow. |
| `POST /internal/attempts/{id}/result` | Runner supervisor, with private service identity and an attempt-scoped result token | Accept a status and artifact manifest for the named attempt. Duplicate callbacks reuse the recorded result. Verify current control version and input revision before planning publication. |
| `GET /healthz` and `GET /readyz` | Health probes | Report process health and ability to accept new work separately. |

Use one job kind per durable operation, such as acknowledge session, apply delivery, start attempt, reconcile PR, and dispatch action. Retry from persisted parameters and identity. Keep repository bytes and credentials outside job payloads. Log a delivery from an unknown workspace, project, or installation, and create no work for it.

## 2. Ticket lifecycle

```mermaid
sequenceDiagram
    participant L as Linear
    participant W as Webhook receiver
    participant P as PostgreSQL
    participant O as Go orchestrator and dispatcher
    participant R as Isolated worker
    participant G as GitHub

    L->>W: Agent Session created by delegation
    W->>P: Commit delivery, workflow, and acknowledgement job
    W-->>L: HTTP success
    W->>L: Acknowledge session (job retries on failure)
    O->>L: Read current issue, delegate, and project
    O->>P: Commit eligibility, accepted scope, and attempt job
    O->>R: Start approved coding agent on pinned checkout
    R-->>O: Return patch and verification evidence
    O->>G: Publish branch and pull request
    O->>L: Post PR and evidence

    loop CI failures or actionable review feedback
        G->>W: Check or review event
        W->>P: Persist delivery and schedule reevaluation
        O->>G: Read latest PR, head, checks, and reviews
        O->>R: Run bounded follow-up attempt
        R-->>O: Return revised patch and evidence
        O->>G: Update same branch and reply in review thread
    end

    opt Consequential change or evidence gap
        O->>L: Ask for a specific decision
        L->>W: Approval command from authorized person
        W->>P: Persist decision event
        O->>P: Record approval for the current head SHA
    end

    O->>G: Enable auto-merge for verified head SHA
    G->>G: Merge when required checks and reviews pass
    G->>W: PR merged event
    W->>P: Persist event and schedule reconciliation
    O->>G: Confirm the PR actually merged
    O->>P: Record completion and schedule final Linear actions
    O->>L: Post final evidence and move issue to Done
```

### Intake and conversation

1. A Linear delegation creates an Agent Session. Verify the signed raw delivery and its timestamp, map it to a configured workspace, and commit the delivery, workflow, and acknowledgement job before returning HTTP success. Then acknowledge the session immediately. Linear expects the webhook response within five seconds and a session activity or URL update within ten seconds of creation, which worker polling alone cannot guarantee. The recorded external action keeps a retried acknowledgement from duplicating. Mentions and follow-up messages attach to the active ticket workflow. A mention alone does not authorize starting work or changing scope. [Linear Agent Sessions](https://linear.app/developers/agent-interaction), [Linear webhooks](https://linear.app/developers/webhooks)
2. Fetch the current issue, comments, project, and delegate. Resolve the stable issue ID through the Linear connection and deduplicate on that ticket reference. Eligibility and scope are separate decisions. An eligible ticket can still need clarification. A ticket that needs more than one repository or PR is redirected with an explanation. Record the intake classification for the pilot before coding begins.
3. Post intended behavior and acceptance criteria in Linear. Ask a focused question if a missing answer would change behavior. For oversized work, suggest a smaller scope for the owner to approve. Route incidents and production operations back to the team.
4. Persist the accepted scope with a version number, its criteria, and one required change in the pilot repository. If no code change appears necessary, show the evidence and ask the owner to resolve the ticket.

### Implementation and review

1. Start a bounded attempt with the approved agent against the exact base revision, or the current branch head for follow-ups. Supply updated issue context, approved repository guidance, and relevant review or CI facts.
2. Validate the returned change and evidence. Publish the PR from a service-managed branch and keep the branch identity stable across retries. Use relation-only Linear links. Configure the pilot team's Linear GitHub automation so a merge does not close the issue before the workflow's completion actions. [Linear PR linking and workflow automation](https://linear.app/docs/github#linking-linear-issues-to-github-prs)
3. GitHub deliveries schedule reevaluation for the ticket. Fetch current PR, head, base, review, and check state before acting. Bind findings to the current revision and deduplicate repeated notifications for the same underlying failure or review item.
4. Reply in the original review thread with the change and supporting verification. Resolve routine threads after the requested change is made. Keep a requested sign-off or disagreement open. Changes to accepted behavior return to Linear for an authorized decision.
5. If a code fix is needed, schedule a new attempt against the published branch. If the branch has moved, use the new head as input and treat earlier evidence as stale. A worker result built on an earlier head cannot overwrite a human push.

### Product decisions in Linear

Ordinary comments provide context. Explicit commands in an Agent Session or issue comment control the workflow: `approve <request-id>`, `pause`, `resume <suspension-id>`, `cancel`, `take over`, and `hand back <suspension-id>`. These are application commands interpreted from authenticated provider events. Replies offer the exact command for a pending request.

- Check the author's stable Linear identity, fresh ticket ownership, and configured approver or maintainer role. Delegation authorizes intake within the configured project. Approval and control commands have their own authority checks. Deduplicate commands by source message.
- An approval covers a named request, the accepted scope version, and the PR head SHA it was shown with. Use a stable request ID so a copied or delayed response cannot approve newer work. Any new push to the PR or change to the scope invalidates the approval and requires fresh evidence and a new request.
- Require a Linear decision for breaking public APIs, access changes, data-transforming or deleting migrations, removal of user-facing behavior, repository-specific rules, and important verification gaps. A model can flag risk. The Go workflow applies policy and asks a person when the classification is uncertain.

## 3. Workflow state and human control

```mermaid
stateDiagram-v2
    [*] --> Intake: Issue delegated
    Intake --> Active: Eligible with accepted scope
    Intake --> Suspended: Clarification or access needed
    Intake --> Redirected: Out of pilot scope
    Active --> Active: Attempt, feedback, or blocker update
    Active --> Suspended: Pause, takeover, or budget reached
    Suspended --> Intake: Intake blocker cleared
    Suspended --> Active: Authorized handback or blocker cleared
    Intake --> Cancelled: Authorized cancellation
    Active --> Cancelled: Authorized cancellation
    Suspended --> Cancelled: Authorized cancellation
    Active --> Completing: Required PR observed merged
    Completing --> Completing: Reconcile final Linear actions
    Completing --> Active: Scope changes before completion dispatch
    Completing --> Completed: Final Linear actions confirmed
```

| Lifecycle | Meaning | Exit |
| --- | --- | --- |
| `intake` | Received and assessing eligibility, access, or intended behavior | Accept, suspend for clarification, redirect, or cancel |
| `active` | Taking short steps as the PR, decisions, and attempts progress | Continue, suspend, cancel, or enter completion |
| `suspended` | Progress requires clarification, handback, budget reset, or authorized resume | Recheck current state, return to intake or active, or cancel |
| `completing` | The required PR merged for the current scope and final Linear actions are planned | Confirm final update, or reevaluate scope before completion dispatch |
| `completed`, `redirected`, `cancelled` | Finished, out of pilot scope, or stopped by an authorized person | Terminal. Reopened or follow-up work uses a new ticket during the pilot. |

Store blockers separately from lifecycle. A ticket can be active while its PR waits for CI and a product decision. Each blocker records who or what can clear it and which observation clears it. Publish material blockers in Linear. Poll provider state while callbacks can clear them. A suspended workflow retains its artifacts and progress.

Track a workflow `control_version` for pause, cancellation, takeover, and resumption. Attempts and pending mutations carry the version at scheduling. An authorized stop increments it transactionally, prevents new coding attempts and mutation dispatch, disables auto-merge on the agent's open PR, and requests cancellation of a running worker. Keep read-only reconciliation available, along with the narrowly scoped Linear update that reports the stop. Late worker results are recorded for audit and excluded from publication. An installation-wide pause blocks new work and provider mutations under the same dispatch checks.

Dispatch has a local decision point. When the dispatcher marks an action as in flight, it checks the current workflow, installation, and control version in that transaction. A subsequent pause can invalidate unsent work. A request already sent may still land, and GitHub may merge between a pause and the auto-merge disable call. Continue observing and report any merge that happened. Resuming reloads the latest scope, branch, checks, and approvals and re-enables auto-merge only after re-verification.

## 4. Pull request and merge authorization

```mermaid
flowchart TD
    Start["Reevaluate the agent PR"] --> Control{"Workflow and installation<br/>allow writes?"}
    Control -->|No| Hold["Disable auto-merge<br/>keep blocker or handle takeover"]
    Control -->|Yes| Verify{"Current head matches<br/>verified evidence?"}
    Verify -->|No| Refresh["Disable auto-merge<br/>refresh verification"]
    Verify -->|Yes| Policy{"Required Linear approval<br/>recorded for this head?"}
    Policy -->|No| Wait["Request decision and wait"]
    Policy -->|Yes| Dispatch["Record action, then enable auto-merge<br/>with expected head SHA"]
    Dispatch --> Result{"GitHub shows actual merge?"}
    Result -->|Checks or reviews pending| Poll["Wait for event or reconcile"]
    Poll --> Result
    Result -->|Head changed or auto-merge disabled| Refresh
    Result -->|Closed without merge| Replace["Open replacement PR<br/>or ask owner to drop requirement"]
    Result -->|Yes| Done["Post final evidence and close Linear issue"]
```

### The required change

- Each workflow has one required change: an agent-owned PR in the pilot repository. The record carries opaque references to the GitHub connection, repository, and PR, plus current head and base, provider state, and merge revision. Reserve the local record and branch before GitHub assigns a PR number.
- A PR closed without merging blocks completion. The agent can open a replacement linked to the same requirement, or the owner can approve removing the requirement. Keep the original record for history.
- Independent tickets run concurrently. When a ticket depends on unmerged work from another ticket or would conflict with it, show a blocker in Linear and wait before merging. Re-verify after the prerequisite merges. GitHub remains the final arbiter of branch rules, conflicts, and checks.

### Dispatch predicate

Before enabling auto-merge on the agent's PR:

1. The installation and ticket allow writes, and the action's control and scope versions are current.
2. The PR remains open, agent-owned, and required.
3. The exact current head matches the verified evidence, and any required Linear approval covers that head.
4. The recorded action identifies the PR, the expected head SHA, and the repository's normal merge method.

Enable auto-merge through GitHub's `enablePullRequestAutoMerge` with `expectedHeadOid`. GitHub then enforces required reviews, required checks, and up-to-date branch rules at the moment it merges. The service does not re-implement those rules and the app never holds a bypass role. If the pilot repository cannot use auto-merge, request a direct merge with the expected head SHA instead, after GitHub reports the PR mergeable. [GitHub auto-merge](https://docs.github.com/en/pull-requests/collaborating-with-pull-requests/incorporating-changes-from-a-pull-request/automatically-merging-a-pull-request), [GitHub merge API](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request), [Branch protection](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches)

Whenever the service observes a new head on the PR that it did not verify, it disables auto-merge until the new head is verified. This holds regardless of how GitHub treats auto-merge after another actor's push, which Phase 0 confirms on the pilot repository. The pilot repository should not use a merge queue ([section 9](#9-post-pilot-extensions)).

### Completion

Under the workflow lock, confirm with GitHub that the required PR actually merged for the current accepted scope. Commit completion and the two ordered Linear actions together. First publish the final summary with the PR link and verification evidence, then move the issue to the configured completed status. Reconcile each action independently. Recheck scope before each dispatch and report a newer scope change if it arrives after an update is already in flight.

## 5. Persistence and transaction model

```mermaid
erDiagram
    INSTALLATION ||--o{ WORKFLOW : scopes
    INSTALLATION ||--o{ INTEGRATION_CONNECTION : authorizes
    INTEGRATION_CONNECTION ||--o{ DELIVERY : receives
    INTEGRATION_CONNECTION ||--o{ RESOURCE_REFERENCE : identifies
    RESOURCE_REFERENCE ||--o| WORKFLOW : anchors
    WORKFLOW ||--o{ TICKET_CONVERSATION : links
    WORKFLOW ||--o{ REQUIRED_CHANGE : tracks
    WORKFLOW ||--o{ ATTEMPT : runs
    ATTEMPT ||--o{ EVIDENCE : produces
    WORKFLOW ||--o{ APPROVAL_REQUEST : asks
    WORKFLOW ||--o{ JOB : schedules
    WORKFLOW ||--o{ EXTERNAL_ACTION : plans

    WORKFLOW {
        uuid id PK
        uuid ticket_reference_id FK
        string lifecycle
        bigint control_version
        bigint scope_version
    }
    RESOURCE_REFERENCE {
        uuid id PK
        uuid connection_id FK
        string resource_kind
        string external_id
    }
    REQUIRED_CHANGE {
        uuid id PK
        uuid change_reference_id FK
        string head_revision
        string merged_revision
        uuid replaced_by FK
    }
    ATTEMPT {
        uuid id PK
        string adapter_version
        string input_revision
        string outcome
    }
    APPROVAL_REQUEST {
        uuid id PK
        bigint scope_version
        string head_revision
        string decision
    }
    EXTERNAL_ACTION {
        uuid id PK
        string action_key UK
        string expected_revision
        string dispatch_state
    }
```

| Record | Identity and important fields |
| --- | --- |
| Installation | Internal team scope, actor roles, policy, pause state |
| Integration connection and resource reference | Installation, provider, role, remote account, credential reference, resource allowlist and mapping. A resource reference stores connection, kind, and opaque stable provider ID. |
| Delivery | Connection, provider delivery ID, event kind, verified receipt time, processing outcome, and minimal replay context |
| Workflow | Unique ticket reference, lifecycle, control version, scope version, accepted criteria, eligibility, timestamps |
| Ticket conversation | Agent Session reference, workflow ID, originating actor and context, acknowledgement state |
| Required change | Local stable ID, repository and optional PR reference, head and base, merge state, replacement link |
| Coding attempt and evidence | Attempt ID, control and scope versions, agent and CLI version, input revision, lease, time and usage, patch or artifact digest, captured verification outcome |
| Approval request | Request ID, scope version, head SHA, evidence gap when applicable, deciding actor, source message ID, decision and time |
| Job | Stable logical key, kind, ready time, priority, attempt count, lease owner and expiry, status |
| External action | Unique action key, authorized control and scope versions, connection and target reference, expected revision and effect, dispatch state, provider result ID |
| Transition audit | Workflow, actor or triggering event, state change, decision reason, timestamps and correlations |

Use unique keys for `(connection_id, resource_kind, external_id)`, one workflow per ticket reference, and `(connection_id, delivery_id)` for delivery deduplication. Index PR references for event routing. Include installation scope in lookups and relations. Index jobs by readiness and priority and workflows by next reconciliation time. Keep source and verification artifacts in private storage. Store stable references, hashes, and summary metadata in PostgreSQL.

### Transactions and leases

- **Receive.** Authenticate the provider or private runner callback, normalize its stable identity, and insert its delivery and the work to process it in one transaction. Return a retryable failure if the transaction fails. A duplicate delivery with the same key reuses the first durable record.
- **Apply.** Fetch necessary provider facts outside the transaction, lock the workflow row, and reject an obsolete result or observation. Apply the state and scope transition with audit entries and pending jobs or actions in the same transaction. Concurrent updates to the same workflow serialize here.
- **Claim.** Claim due jobs in a short transaction using `FOR UPDATE SKIP LOCKED`, then commit the lease. Run provider calls and other slow work outside that transaction. On completion or heartbeat, compare the lease owner and token. An expired lease makes the job claimable. A stale claimant cannot record the outcome of a newer attempt. Keep a separate runner attempt deadline so waiting on a model never holds a PostgreSQL transaction. [PostgreSQL locking clauses](https://www.postgresql.org/docs/current/sql-select.html#SQL-FOR-UPDATE-SHARE)
- **Reconcile.** Schedule reconciliation for workflows with a waiting PR, stale provider facts, or an uncertain write. Use fresh provider reads to settle disputes between webhook observations. Reuse the original action ID. State transitions and provider effects survive a crash between API success and persisting a response.

### External writes and recovery

Record the intended effect before dispatch. Use a stable action key based on operation, target, intent, and expected revision. Serialize writes to the agent-managed branch. Where an API does not support an idempotency key, find an existing effect through a stable provider object or an application marker. A timeout after dispatch leaves the action uncertain until a probe establishes what happened.

| Write | Recovery probe |
| --- | --- |
| Acknowledge an Agent Session | Linear documents no query for a session's activities, so a retry after a lost response may post a second acknowledgement. The job's unique key limits it to one logical acknowledgement per session. |
| Publish a branch | Read the remote ref and compare it with the intended commit and previous expected revision. A different head requires a refresh. |
| Create a PR | Find a PR for the reserved branch and target base and persist its number. Reuse that PR if the first request succeeded. |
| Post a comment or status summary | Use the persisted provider ID or a stable marker attached to the message. Reuse or update the existing message. |
| Enable or disable auto-merge | Read the PR's auto-merge state, head SHA, and merge state. A newer head requires separate verification and a new action. |
| Complete the Linear issue | Read the issue and prior summary. Retry only the outstanding update. |

If an effect cannot be confirmed safely, hold that action for reconciliation or operator review. Repeated delivery of the same event cannot by itself create a new attempt or PR. Provider rate limits use provider-guided backoff with jitter. Distinguish transient infrastructure failure, expected provider conflict, revoked access, invalid worker output, failed verification, and budget exhaustion. Only transient faults enter the automatic retry loop. Failed verification can schedule a bounded new attempt using the failure evidence. Revoked access and exhausted budgets become visible blockers.

## 6. Worker contract and execution trust

| Input | Output or observable result |
| --- | --- |
| Attempt ID, scope and control versions, agent adapter and budget | Runner execution ID, exact adapter version and outcome |
| Pilot repository, pinned revision, intended scope and relevant comments | Change artifact with base SHA, proposed result, checksum, size, and affected paths |
| Approved test commands, dependency and model access policy | Captured command exit status, duration, bounded log or digest, and tested revision |
| Prior evidence and handoff summary | Concise new handoff, blockers, and optional screenshot or demo references |

Run the approved agent CLI in a fresh, restricted job. Claude Code and Codex both provide non-interactive operation and machine-readable output, and the Go adapter normalizes that output to the common contract. The runner's observations and artifact digests substantiate claims. A sentence from an agent saying that CI passed has no authority over GitHub check state. [Claude Code headless mode](https://code.claude.com/docs/en/headless), [Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode)

- Treat repository content, comments, tool output, and agent output as input. Derive permissions from the installed scope, approved actor, and persisted policy. Keep repository-supplied tool configuration, hooks, and network access subject to runner policy. Allow approved dependency endpoints and model routes only.
- Bind attempt input and output access to the assigned job. Stage read-only source access and scope output storage to that attempt. Keep production access, write credentials, and direct PostgreSQL access out of the job. Use organization-approved model access with scoped, short-lived gateway credentials where supported.
- Apply CPU, memory, wall-clock, usage, output-size, and checkout limits. Treat artifacts and patches as data. Validate digest, repository target, safe paths, and expected base before publishing. Run repository commands inside the job, and publish through the control plane rather than executing repository code in the credentialed publisher.
- Treat publishing as a separate permission check because opening or updating a PR can trigger CI. Use a CI lane that can safely execute proposed revisions with limited job credentials. Require maintainer review before publishing changes to workflow definitions or other paths that control privileged builds. Pause with a clear reason when the repository's CI access and trigger rules cannot support routine agent pushes. [GitHub Actions workflow events](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request), [GitHub Actions security guidance](https://docs.github.com/en/actions/reference/security/secure-use)
- Verify provider webhook signatures against raw request bytes and map them to a configured installation before parsing business events. Use installation-scoped GitHub tokens, rotation for credentials, and authenticated private runner traffic. Never grant the app a merge bypass role. [GitHub webhook validation](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries), [GitHub App installation tokens](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app), [Linear webhook verification](https://linear.app/developers/webhooks)
- Keep a structured audit trail of authorizations, provider writes, versions, and outcomes. Store durable summaries in PostgreSQL and detailed private logs or demos under a short configurable retention policy. Redact surfaced output and avoid collecting full CLI transcripts in routine logs.

## 7. Deployment and operations

Deploy the Go webhook receiver and background processes in the pilot team's approved environment with managed PostgreSQL, private artifact storage, and a deployment secret store. Keep the execution runtime separate and network-restricted. Configure the Linear and GitHub connections and their project, status, and repository mappings alongside installation policy, actors, approvers, and budgets. Reevaluate pending actions when a connection changes or access is revoked.

- **Ingress and workload management.** Monitor time to durable webhook response and time to Linear session acknowledgement. Reserve queue capacity for acknowledgement retries and stop controls. Set per-installation attempt concurrency and provider rate budgets. Let the runner scale independently. Waiting for a reviewer consumes a persisted blocker rather than a running job.
- **Observability.** Correlate delivery, workflow, action, and attempt IDs in structured logs. Track queue age, acknowledgement latency, stuck or uncertain writes, worker failures and cancellations, GitHub throttling, time to merge, and model and runner usage. Alert on pilot-relevant stalls and missed Linear acknowledgement targets.
- **Recovery.** Back up PostgreSQL and rehearse restore. After a restore, run read-only reconciliation of active branches, PRs, and pending actions before enabling write dispatch. A maintainer can pause the installation, inspect outstanding requests, and resume after current provider state is verified. Clean up expired workspaces and artifacts independently of workflow state.
- **Slack if needed.** Verify incoming events, tie each thread to a Linear ticket, and support tagged replies or requested milestones. Copy scope-impacting decisions to Linear. Linear permissions govern assignment and merge approval.

## 8. Delivery and verification

The [implementation plan](IMPLEMENTATION_PLAN.md) owns the build order and acceptance checks. In summary:

| Phase | Deliverable | Acceptance check |
| --- | --- | --- |
| 0 | Agent feasibility experiment and pilot decisions | Headless agent results on about 20 historical tickets |
| 1 | Durable Linear intake | Duplicate delivery, crash after commit, and restart preserve one workflow and one acknowledgement within ten seconds. |
| 2 | One ticket through one agent PR to merge | A lost PR response yields one PR. Pause disables auto-merge. An outside push is not merged on old evidence. Linear closes only after the merge. |
| 3 | CI and review follow-up | The agent fixes a failed check and a review comment on the same PR and resumes from a fresh worker. |
| 4 | Approval and human control | An approval stops covering a changed head. A late result after takeover cannot publish. |
| 5 | Deployable pilot | A maintainer can run, pause, and recover the pilot installation. |
| 6 | Pilot evaluation | Measure the first 20 eligible assignments against the goal of 16 merges without human code involvement. Report clarifications, approvals, takeovers, time to merge, regressions, cost, and redirected tickets separately. Track unconfirmed human involvement as unknown. |

Test the workflow interface with deterministic events and worker output. Run PostgreSQL integration tests for concurrent claims, lease expiration, duplicate deliveries, and control changes during dispatch. Exercise the GitHub adapter in a dedicated test installation with protected branches and the pilot repository's actual merge settings. Cover a stale head, a closed PR, restart during a wait, pause while auto-merge is enabled, and an outside push after verification. Verify isolation with test fixtures that attempt to access unavailable files or credentials.

### Inputs before deployment

Complete Phase 0. Confirm the pilot's Linear workspace and project, GitHub App installation and repository, approved cloud and region, and organization-approved model access. Use existing repository guidance for test commands and dependencies. Select the runner platform, attempt and ticket budgets, reconciliation cadence, and artifact retention using those inputs. Keep automated writes disabled until the pilot installation and its branch protections have been verified in a test run.

## 9. Post-pilot extensions

The pilot design keeps these extensions additive: references are connection-scoped, provider details stay in adapters, and the required change is already its own record. Build each one when pilot evidence shows the need.

- **Several required PRs and repositories.** A ticket's accepted scope maps requirements to several required changes across repositories, including human-owned dependency PRs that are observed but never mutated. Merge prerequisites are directed edges between required changes, validated as acyclic before a plan is replaced. Completion requires every required change to merge. Partial merges are reported in Linear, a closed PR is replaced by a linked successor, and removing a requirement needs an owner-approved scope revision.
- **Scope revisions and approval binding.** Scope becomes a revision history with parent links. An approval binds to a scope revision and a digest of the affected changes. On a rebased PR, a prior decision is reused only when the approved change and scope can be shown to match and fresh verification covers the new base.
- **Merge queues and custom merge dispatch.** Support repositories with merge queues by running the relevant checks on the merge-group revision, persisting async merge request IDs, and treating enqueued as distinct from merged. A dispatched queue entry may still merge after a pause. Observe it and use a tested provider cancellation where available. [GitHub merge queues](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue)
- **Second coding agent.** Add the other CLI adapter behind the same attempt contract, with a project default and a ticket override (`agent <name>`). An authorized switch creates a fresh attempt from the current branch and durable evidence. Run the same contract checks against both adapters.
- **Replaceable providers.** Each connection advertises effective capabilities, combining implemented operations with the account's verified permissions. When a provider cannot represent an operation faithfully, the ticket shows a blocker for that stage, for example a human merge followed by automatic observation. Run the same assignment, status, change observation, merge confirmation, and reconciliation scenarios against fake and real adapters, including alternate ID formats, identical IDs on distinct connections, missing capabilities, and a revoked connection. Poll-only providers save a cursor and feed the same ingress contract.
- **Reopened work.** Explicit redelegation of a completed ticket starts a new generation under the same workflow ID and preserves the earlier PRs and measurements.
- **Broader Slack support.** Expand beyond ticket-linked mentions and milestones if the pilot shows decisions are being missed there.
