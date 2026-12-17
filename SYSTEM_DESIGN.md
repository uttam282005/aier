# AI engineer · Technical system design

A Go application owns delegated tickets through review, CI, and verified merge. It runs Claude Code or Codex in isolated workers and stores progress in PostgreSQL. Linear and GitHub are the first ticket tracker and code host adapters. Slack is the optional messaging adapter for the pilot. A ticket can wait days for a person or provider without keeping a coding worker running.

[Interview walkthrough](docs/system-design-walkthrough.md) · [Product decisions](PRODUCT_DECISIONS.md) · [Domain glossary](CONTEXT.md) · [Editable Excalidraw board](docs/diagrams/ai-engineer-system.excalidraw) · [Implementation plan](IMPLEMENTATION_PLAN.md) · [Go repository layout](REPO_LAYOUT.md)

## Scope and assumptions

V1 serves one pilot team and the repositories it connects. It owns small bugs and features, including coordinated changes across connected repositories and explicitly linked, human-owned dependency PRs. Assignment, clarification, approvals, and workflow control happen in Linear. GitHub is where code and review live. Slack is conditional on how the pilot team makes decisions. The workflow ends at merge. Production rollout and immediate incident handling stay with the team.

Go, PostgreSQL, selectable isolated Claude Code and Codex workers, and GitHub-enforced merge requirements are confirmed. The schema, internal interfaces, command examples, and deployment topology below specify the implementation design. The cloud, runner implementation, provider credentials, resource budgets, and retention periods depend on the pilot environment.

## Diagram viewer

Open [the editable board](docs/diagrams/ai-engineer-system.excalidraw) in [Excalidraw](https://excalidraw.com/) with **Open**, or drag the file onto the canvas. The board contains five editable panels. To import an individual source, copy its `.mmd` contents into **Mermaid to Excalidraw**. The Markdown document also embeds every source for Mermaid-enabled viewers. [Excalidraw Mermaid import](https://plus.excalidraw.com/docs/mermaid-to-excalidraw)

| View | Mermaid source |
| --- | --- |
| System architecture and trust boundaries | [architecture.mmd](docs/diagrams/architecture.mmd) |
| Delegation through review and merge | [ticket-sequence.mmd](docs/diagrams/ticket-sequence.mmd) |
| Workflow lifecycle and human control | [workflow-state.mmd](docs/diagrams/workflow-state.mmd) |
| Per-PR merge authorization and completion | [merge-gate.mmd](docs/diagrams/merge-gate.mmd) |
| Durable data relationships | [data-model.mmd](docs/diagrams/data-model.mmd) |

## 1. Architecture

```mermaid
flowchart LR
    Linear["Ticket tracker adapter<br/>Linear in the pilot"]
    GitHub["Code host adapter<br/>GitHub in the pilot"]
    Slack["Messaging adapter<br/>Slack if needed in the pilot"]

    subgraph Control["Go control plane"]
        Ingress["Provider event ingress"]
        Orchestrator["Provider-neutral ticket orchestrator"]
        Dispatcher["Action dispatcher<br/>and reconciler"]
    end

    DB[("PostgreSQL<br/>Workflow, jobs, and action log")]
    Artifacts[("Private artifact storage<br/>Patches, logs, and demos")]
    subgraph Execution["Isolated execution environment"]
        Runner["Runner supervisor"]
        Job["Ephemeral coding attempt<br/>Claude Code or Codex"]
    end
    Models["Approved model endpoints<br/>and dependency registries"]
    Secrets["Connection configuration<br/>Capabilities and credential references"]

    Linear --> Ingress
    GitHub --> Ingress
    Slack -.-> Ingress
    Ingress -->|Persist delivery and jobs| DB
    Orchestrator <-->|Apply transition and schedule work| DB
    Dispatcher <-->|Claim and reconcile actions| DB
    Dispatcher -->|Questions, approvals, and status| Linear
    Dispatcher -->|Branches, replies, and merges| GitHub
    Dispatcher -.-> Slack
    Dispatcher -->|Scoped attempt launch| Runner
    Runner -->|Run selected adapter| Job
    Job -->|Restricted egress| Models
    Runner <-->|Attempt inputs and outputs| Artifacts
    Runner -->|Attempt result reference| Ingress
    Secrets -->|Scoped connections| Dispatcher
```

| System | Authority |
| --- | --- |
| Ticket tracker | Current ticket, human ownership, ticket conversations, product decisions, and visible workflow status |
| Code host | Repository refs, change request head and base, reviews, required checks, rules, and actual merge state |
| Messaging app | Linked conversations, mentions, and milestone delivery. The ticket tracker supplies workflow authority. |
| PostgreSQL | Accepted scope, workflow control, outstanding blockers, job leases, attempted writes, effective approvals, and ticket-to-PR relationships |
| Isolated runner | Temporary checkouts and observations from a particular coding attempt |
| Private artifact storage | Patches, test output, and optional demo files with integrity metadata and retention rules |

One Go application deploys a public webhook receiver and private background processes. Its Go modules own ticket transitions, provider communication, and dispatch. The separately deployed runner receives a scoped attempt. PostgreSQL and provider credentials stay in the control plane. Runner results reach an authenticated private callback or are polled by the dispatcher.

### Go modules

| Module | Interface | Behavior kept inside |
| --- | --- | --- |
| `workflow` | Apply a verified event or current provider observation to a ticket and return the next durable work | Eligibility, scope, blockers, active control, PR requirements, and completion rules |
| `store` | Commit a transition with jobs and actions, claim leased work, and record outcomes | SQL transactions, idempotency keys, concurrency constraints, and lease recovery |
| `integrations` | Resolve a scoped connection and its effective capabilities by resource or ingress route | Provider selection, connection and capability validation, and resource routing |
| `integrations/linear`, `integrations/github`, `integrations/slack` | Implement the operations used by the corresponding role | Provider authentication, payloads, event normalization, status mapping, pagination, API errors, and uncertain-write probes |
| `execution` | Start, observe, or cancel a bounded attempt | Runner allocation, Claude Code and Codex CLI adapters, artifact manifests, and outcome normalization |
| `dispatch` | Execute or reconcile one recorded action | Current authority checks, external action idempotency, timeout classification, and provider backoff |

Keep provider payloads and agent-specific output formats behind their adapters. The workflow consumes typed facts such as `TicketAssigned`, `ChangeRequestObserved`, `ApprovalRecorded`, and `AttemptFinished`. Keep accepted scope and authorization in Go. The webhook receiver and background processes share this code and deploy from the same versioned build.

### Adding or replacing an integration

Use several small, typed Go interfaces at the ingress, application, and dispatch seams. Define them near the callers and inject the adapter selection from `cmd/aier`, which wires the configured connections. A provider adapter can satisfy one or more roles. The workflow owns lifecycle, scope, and authorization. It handles domain events and requests typed operations by role and resource.

| Role | Core operations | Capability examples and handling |
| --- | --- | --- |
| Ticket tracker | Read ticket, assignee, and comments. Observe assignments and commands. Deliver summaries and configured status updates. | A native agent session is optional. Without it, use a configured assignment event or polling rule, and acknowledge on the ticket. Use provider actor IDs for commands. If assignment or completion cannot be represented faithfully, hold that stage and display the missing capability where the connection supports updates. |
| Code host | Resolve repo and revision. Observe change requests, review, CI, and actual merge. Publish revisions and request review or merge where supported. | Test expected-revision merges and branch-policy enforcement before enabling automatic merge. When either guarantee is unavailable, request a human merge and observe the result. Treat queueing and thread resolution as optional. A host must expose reliable merge observations to drive automatic ticket completion. |
| Messaging | Resolve an explicitly linked conversation and receive or send an authorized thread message. | Enable only configured reply and milestone capabilities. Record scope-changing decisions in the tracker with a verified actor. Tracker-owned controls and approvals continue to operate when the messaging connection is unavailable. |

- **Scope each connection.** An installation can have multiple connections. A connection specifies provider and role, remote account or site, credential reference, allowed projects or repositories, and effective capabilities. Bind each tracked ticket to its tracker connection and each repository to its configured code-host connection. Resolve dispatch targets from those bindings. This permits mixing providers and using multiple accounts on the same provider without changing workflow rules.
- **Use opaque, connection-scoped IDs.** A reference consists of `connection_id`, resource kind, and the provider's stable external ID as text. Keep labels, display URLs, status names, and payloads in adapter data. A conversation ID, PR number, or human-readable issue key is never a workflow primary key. Route ingress through a registered connection and validate scope before normalizing it. For poll-only providers, save a cursor and normalize observations through the same application entry point.
- **Preserve capabilities and authority across adapters.** Combine implemented operations with the installed account's verified permissions and resource configuration. Pin each external action to its exact connection, target, and expected revision before dispatch. Recheck capability and authorization on dispatch or retry. Use separate idempotency identities for different connections and let adapters own response probes. Never exchange actor identity between platforms based on a matching display name or email. Require an explicit verified association where workflows link accounts.
- **Prove the seam with contract tests.** Run the same assignment, status, change observation, merge confirmation, and reconciliation scenarios against the relevant fake and real adapters. Include alternate ID and state formats, same IDs on distinct connections, missing capabilities, and a disabled or revoked connection. A second provider should require its registration, configuration, mapping, and contract tests. Extend the common model only when it introduces a real workflow concept.

### Transport interfaces

| Interface | Caller and authentication | Contract |
| --- | --- | --- |
| `POST /webhooks/linear` | Linear, with signed raw delivery and mapped workspace | Persist a supported delivery before responding. Prioritize new Agent Session acknowledgement jobs. |
| `POST /webhooks/github` | GitHub App, with signed raw delivery and mapped installation | Persist a supported review, check, PR, or installation event, then schedule reconciliation for the affected workflow. |
| `POST /internal/attempts/{id}/result` | Runner supervisor, with private service identity and an attempt-scoped result token | Accept a status and artifact manifest for the named attempt. Duplicate callbacks reuse the recorded result. Verify current control version and input revisions before planning publication. |
| `GET /healthz` and `GET /readyz` | Health probes | Report process health and ability to accept new work separately. |

Use one job kind per durable operation, such as acknowledge session, apply delivery, start attempt, reconcile PR, and dispatch action. Retry from persisted parameters and identity. Keep repository bytes and credentials outside job payloads.

The pilot routes register provider-specific authentication and connection resolution while sharing the same receipt transaction and processing pipeline. Additional provider routes or polling jobs feed the same normalized ingress contract.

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
    W->>P: Commit delivery and acknowledgement job
    W-->>L: HTTP success
    O->>L: Acknowledge session and read current issue
    O->>P: Commit workflow, accepted scope, and attempt job
    O->>R: Start selected coding agent on scoped checkouts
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
        O->>P: Record approval against the scope and change
    end

    O->>G: Request merge for evaluated head SHA
    G-->>O: Accepted, enqueued, merged, or rejected
    G->>W: PR merged event
    W->>P: Persist event and schedule reconciliation
    O->>G: Confirm each required PR actually merged
    O->>P: Record completion and schedule final Linear actions
    O->>L: Post final evidence and move issue to Done
```

### Intake and conversation

1. A Linear delegation creates an Agent Session. Verify the signed raw delivery, map it to an installed workspace, and commit the delivery plus an acknowledgement job before returning HTTP success. Give acknowledgement its own fast path. Linear expects the webhook response within five seconds and a session activity or URL update within ten seconds of creation. Mentions and follow-up messages attach to the active ticket workflow when appropriate. A mention alone does not authorize starting work or changing scope. [Linear Agent Sessions](https://linear.app/developers/agent-interaction), [Linear webhooks](https://linear.app/developers/webhooks)
2. Fetch the current issue, comments, configured project, repository mapping, and delegate. Resolve the stable issue ID through the Linear connection and deduplicate on that ticket reference. Eligibility and scope are separate decisions. An eligible ticket can still need clarification. Record the intake classification for the pilot before coding begins.
3. Post intended behavior and acceptance criteria in Linear. Ask a focused question if a missing answer would change behavior. For oversized work, suggest a smaller scope for the owner to approve. Route incidents and production operations back to the team.
4. Resolve repositories from the installation's allowed mapping. Persist accepted scope with a revision, intended repositories, and criteria. If no code change appears necessary, show the evidence and ask the owner to resolve the ticket. The autonomous merge route requires an explicit, nonempty set of required PRs.

### Implementation and review

1. Choose the agent from the project default or ticket override. Start a bounded attempt against exact base and branch revisions. Supply updated issue context, approved repository guidance, and relevant review or CI facts.
2. Validate the returned changes and evidence. Publish each agent-owned PR from a service-managed branch and keep the branch identity stable across retries. Use relation-only Linear links. Check the pilot team's Linear PR automation so merge-driven status changes follow the workflow's definition of done. [Linear PR linking and workflow automation](https://linear.app/docs/github#linking-linear-issues-to-github-prs)
3. GitHub deliveries schedule reevaluation for the affected ticket and PR. Fetch current PR, head, base, review, and check state before acting. Bind findings to the current revision and deduplicate repeated notifications for the same underlying failure or review item.
4. Reply in the original review thread with the change and supporting verification. Resolve routine threads after the requested change is made. Keep a requested sign-off or disagreement open. Changes to accepted behavior return to Linear for an authorized decision.
5. If a code fix is needed, schedule a new attempt against the published branch. If the branch has moved, use the new head as input and reassess stale evidence. A worker result built on an earlier head cannot overwrite a human push.

### Product decisions in Linear

Ordinary comments provide context. Explicit actions in an Agent Session or issue comment control the workflow. Example command forms are `approve <request-id>`, `pause`, `resume`, `cancel`, `take over`, and `agent <enabled-agent>`. These are application commands interpreted from authenticated provider events. Replies can offer the exact action for a pending request.

- Check the author's stable Linear identity, fresh ticket ownership, and configured approver or maintainer role. Delegation authorizes intake within the configured project. Approval and control commands have their own authority checks.
- A merge approval covers a named approval request, accepted scope revision, affected PR revisions, and the behavior or evidence gap being approved. Use a stable request ID so a copied or delayed response cannot approve newer work.
- Require a Linear decision for breaking public APIs, access changes, data-transforming or deleting migrations, removal of user-facing behavior, and repository-specific rules. A model can flag risk. The Go workflow applies policy and asks a person when the classification is uncertain.
- A changed scope or materially changed approved behavior invalidates approval. Refresh evidence for every changed revision. On a rebased PR, reuse a prior decision only when the approved change and scope can be shown to match and fresh verification covers the new base. Otherwise ask again.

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
    Active --> Completing: Every required PR observed merged
    Completing --> Completing: Reconcile final Linear actions
    Completing --> Active: Scope changes before completion dispatch
    Completing --> Completed: Final Linear actions confirmed
    Completed --> Intake: Explicit redelegation of reopened work
```

| Lifecycle | Meaning | Exit |
| --- | --- | --- |
| `intake` | Received and assessing eligibility, access, or intended behavior | Accept, suspend for clarification, redirect, or cancel |
| `active` | Taking short steps as PRs, decisions, and attempts progress | Continue, suspend, cancel, or enter completion |
| `suspended` | Progress requires clarification, handback, budget reset, or authorized resume | Recheck current state, return to intake or active, or cancel |
| `completing` | All required merges observed for the current scope and final Linear actions planned | Confirm final update, or reevaluate scope before completion dispatch |
| `completed` | Completion recorded and final Linear actions confirmed | Explicit redelegation after reopening starts a new work generation |
| `redirected`, `cancelled` | Pilot ineligible or stopped by an authorized person | Remain terminal for this generation and retain its history |

Store blockers separately from lifecycle. A ticket can be active while one PR waits for CI and another needs a product decision. Each blocker records the affected scope or PR, who or what can clear it, and which observation clears it. Publish the material blockers in Linear. Poll provider state while callbacks can clear them. A suspended workflow retains its artifacts and progress.

Track a workflow `control_version` for pause, cancellation, takeover, and resumption. Attempts and pending mutations carry the version at scheduling. An authorized stop increments it transactionally, prevents new coding attempts and mutation dispatch, and requests cancellation of a running worker. Keep read-only reconciliation available, along with the narrowly scoped Linear update that reports the stop. Late worker results are recorded for audit and excluded from publication. An installation-wide pause blocks new work and provider mutations under the same dispatch checks.

Dispatch has a local decision point. When the dispatcher marks an action as in flight, it checks the current workflow, installation, and version under a transaction. A subsequent pause can invalidate unsent work. An already dispatched request may still land, including one waiting in a GitHub merge queue. Continue observing it and report any observed merge or other effect. Use a tested provider cancellation operation where the installation supports it, and show an unresolved queue state while waiting. Resuming reloads the latest scope, branches, checks, and approvals.

## 4. Pull requests and merge authorization

```mermaid
flowchart TD
    Start["Reevaluate required pull request"] --> Ownership{"Agent owns the PR?"}
    Ownership -->|Human owned| Observe["Observe only<br/>Track required merge"]
    Ownership -->|Agent owned| Control{"Workflow allows merge dispatch?"}
    Control -->|No| Wait["Keep blocker or handle takeover"]
    Control -->|Yes| Predecessors{"Required predecessors merged?"}
    Predecessors -->|No| Wait
    Predecessors -->|Yes| Verify{"Current head and base context<br/>match verified change?"}
    Verify -->|No| Refresh["Refresh revision and verification"]
    Verify -->|Yes| Policy{"Required Linear decisions recorded<br/>and GitHub permits merge or enqueue?"}
    Policy -->|No| Wait
    Policy -->|Yes| Dispatch["Record action, then request merge<br/>with expected head SHA"]
    Dispatch --> Result{"GitHub shows actual merge?"}
    Result -->|Pending or enqueued| Poll["Wait for event or reconcile"]
    Poll --> Result
    Result -->|Rejected or superseded| Refresh
    Result -->|Yes| All{"Every required PR merged?"}
    Observe --> All
    All -->|No| Wait
    All -->|Yes| Done["Post final evidence and close Linear issue"]
```

### Required set and dependencies

- Each tracked change request carries opaque references to the code-host connection, repository, and external change request. It also carries ownership, current head and base, provider state, optional merge revision, and the scope requirement it delivers. Reserve a stable local record and branch before the host assigns a change request ID. The GitHub adapter maps its repo ID and PR number into these references.
- Model merge prerequisites as directed edges between required PRs. Validate their direction and reject cycles before replacing a plan. A human-owned dependency is observed and counted toward completion. Only agent-owned PRs are mutated by the agent.
- A closed unmerged PR blocks completion. Replace it with a linked successor for the same requirement or obtain the ticket owner's approval to remove that requirement from scope. Keep the original record for history.
- Independent tickets run concurrently. When the change depends on an earlier PR or conflicts with work already tracked, record the dependency and refresh verification after the prerequisite merges. GitHub remains the final arbiter of branch rules, conflicts, checks, and queues. Cross-repository merges take effect individually. If a later PR stalls, report the partial state and keep the issue open.

### Dispatch predicate

Before an agent-owned PR is sent for merge:

1. The installation and ticket allow writes, and the action's control and scope versions are current.
2. The PR remains required, open, and agent-owned, and all recorded prerequisites have merged.
3. The exact candidate head and its relevant base context match the verified evidence. Required Linear approvals still cover the current change and scope.
4. GitHub's current state allows the merge or enqueue operation under the repository's rules, including its required reviews and checks. Queue-specific CI can run on the merge group's combined revision after enqueue.
5. The recorded merge intent identifies the PR, expected head SHA, and the repository's normal merge mode. GitHub evaluates its rules at the write. Avoid bypass permissions for the app.

Use the available GitHub merge operation that respects repository settings. For asynchronous merge, persist the request ID when returned and poll the provider if the response is lost. Accepted and enqueued are separate from merged. A queue failure or changed head returns the PR to reevaluation. If the pilot repository uses merge queues, check that its CI handles the merge-group revision before enabling agent merge. [GitHub merge API](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request-asynchronously), [Branch protection](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches), [GitHub merge queues](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/configuring-pull-request-merges/managing-a-merge-queue)

### Completion

Under the workflow lock, evaluate the current accepted scope and required set. Enter `completing` only after GitHub confirms every required PR actually merged. Commit completion and the two ordered Linear actions together. First publish the final summary with PR links and verification evidence, then move the issue to the configured completed status. Reconcile each action independently. Recheck scope before each dispatch and report a newer scope change if it arrives after an update is already in flight. Reopened work requires explicit redelegation and starts a new generation under the same workflow ID. Preserve the previous PRs and measurements.

## 5. Persistence and transaction model

```mermaid
erDiagram
    INSTALLATION ||--o{ WORKFLOW : scopes
    INSTALLATION ||--o{ INTEGRATION_CONNECTION : authorizes
    INTEGRATION_CONNECTION ||--o{ DELIVERY : receives
    INTEGRATION_CONNECTION ||--o{ RESOURCE_REFERENCE : identifies
    RESOURCE_REFERENCE ||--o| WORKFLOW : anchors
    WORKFLOW ||--o{ TICKET_CONVERSATION : links
    WORKFLOW ||--o{ SCOPE_REVISION : defines
    WORKFLOW ||--o{ REQUIRED_CHANGE : tracks
    SCOPE_REVISION }o--o{ REQUIRED_CHANGE : includes
    REQUIRED_CHANGE ||--o{ CHANGE_DEPENDENCY : predecessor
    REQUIRED_CHANGE ||--o{ CHANGE_DEPENDENCY : successor
    SCOPE_REVISION ||--o{ ATTEMPT : guides
    ATTEMPT ||--o{ EVIDENCE : produces
    SCOPE_REVISION ||--o{ APPROVAL_REQUEST : governs
    APPROVAL_REQUEST ||--o| APPROVAL_DECISION : receives
    WORKFLOW ||--o{ JOB : schedules
    WORKFLOW ||--o{ EXTERNAL_ACTION : plans

    WORKFLOW {
        uuid id PK
        uuid ticket_reference_id FK
        string lifecycle
        bigint control_version
    }
    RESOURCE_REFERENCE {
        uuid id PK
        uuid connection_id FK
        string resource_kind
        string external_id
    }
    REQUIRED_CHANGE {
        uuid id PK
        uuid repository_reference_id FK
        uuid change_reference_id FK
        string ownership
        string head_revision
        string merged_revision
    }
    ATTEMPT {
        uuid id PK
        string adapter_version
        string input_revision_set
        string outcome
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
| Installation | Internal team scope, actor roles, policy revision, configuration state |
| Integration connection and resource reference | Installation, provider, role, remote account, credential reference, effective capabilities, resource allowlist and mapping. A resource reference stores connection, kind, and opaque stable provider ID. |
| Delivery | Connection, provider delivery or observation ID, event kind, verified receipt time, processing outcome and minimal replay context |
| Workflow | Unique ticket reference, lifecycle, generation, control version, current scope revision, selected agent, eligibility, timestamps |
| Ticket conversation | Provider conversation reference, workflow ID, originating actor/context and acknowledgement state |
| Scope revision | Workflow and generation, parent revision, accepted criteria, repositories, required change references, author or recorded authority |
| Required change and dependency | Local stable ID, repository reference, optional external change request reference, current scope membership, ownership, head/base, merge state, directed predecessor relation |
| Coding attempt and evidence | Attempt ID, control and scope versions, agent and CLI version, input revisions by repository, lease, time and usage, patch or artifact digest, captured verification outcome |
| Approval request and decision | Request ID, exact scope revision and affected change digest or heads, evidence gap when applicable, actor identity, source message ID, decision time |
| Job | Stable logical key, kind, ready time, priority, attempt count, lease owner/expiry, status |
| External action | Unique action key, authorized scope and control versions, connection and target reference, expected revision and effect, dispatch state, provider operation or result ID |
| Transition audit | Workflow and generation, actor or triggering event, state change, decision reason, timestamps and correlations |

Use unique keys for `(connection_id, resource_kind, external_id)`, one workflow per ticket reference, and `(connection_id, delivery_id)` for delivery deduplication. Index known change references for event routing and scope action and job identities to the target connection where applicable. Include installation scope in lookups and relations. Use foreign keys to keep workflow-scoped references within the same installation, including when a ticket and repository use different connections. Index jobs by readiness and priority and workflows by next reconciliation time. Keep source and verification artifacts in private storage. Store stable references, hashes, and summary metadata in PostgreSQL.

### Transactions and leases

- **Receive.** Authenticate provider or private runner callback, normalize its stable identity, and insert its delivery and work to process it in one transaction. Return a retryable failure if the transaction fails. A duplicate delivery with the same key reuses the first durable record.
- **Apply.** Fetch necessary provider facts outside the transaction, lock the workflow row, and reject an obsolete result or observation. Apply the state and scope transition with audit entries and pending jobs or actions in the same transaction. Concurrent updates to the same workflow serialize here. Acquire multiple locks in stable order for the few operations that touch related records.
- **Claim.** Claim due jobs in a short transaction using row locking with `FOR UPDATE SKIP LOCKED`, then commit the lease. Run provider calls and other slow work outside that transaction. On completion or heartbeat, compare the lease owner and token. An expired lease makes the job claimable. A stale claimant cannot record the outcome of a newer attempt. Keep a separate runner attempt deadline and lease so waiting on a model never holds a PostgreSQL transaction. [PostgreSQL locking clauses](https://www.postgresql.org/docs/current/sql-select.html#SQL-FOR-UPDATE-SHARE)
- **Reconcile.** Schedule reconciliation for workflows with waiting PRs, stale provider facts, and ambiguous writes. Use fresh provider reads to settle disputes between webhook observations. Reuse the original action ID. State transitions and provider effects survive a crash between API success and persisting a response.

### External writes and recovery

Record the intended effect before dispatch. Use a stable action key based on operation, target, intent, and expected revision. Serialize writes to the same agent-managed ref. Where an API does not support an idempotency key, find an existing effect through a stable provider object or an application marker. A timeout after dispatch leaves the action uncertain until a probe establishes what happened.

| Write | Recovery probe |
| --- | --- |
| Publish a branch | Read the remote ref and compare it with the intended commit and previous expected revision. A different head requires a refresh. |
| Create a PR | Find a PR for the reserved branch and target base and persist its provider ID. Reuse that PR if the first request succeeded. |
| Post a comment or status summary | Use the persisted provider ID or a stable marker attached to the message. Reuse or update the existing message. |
| Request merge | Reconcile the asynchronous request ID when available, current PR and queue state, and the merge commit. A newer PR head requires a separate authorization and action. |
| Complete the Linear issue | Read the issue and prior summary. Retry only the outstanding update for the current generation. |

If an effect cannot be confirmed safely, hold that action for reconciliation or operator review. Repeated delivery of the same event cannot by itself create a new attempt or PR. Provider rate limits use provider-guided backoff with jitter. Distinguish transient infrastructure failure, expected provider conflict, revoked access, invalid worker output, failed verification, and budget exhaustion. Only transient faults enter the automatic retry loop. Failed verification can schedule a bounded new attempt using the failure evidence. Revoked access and exhausted budgets become visible blockers.

## 6. Worker contract and execution trust

| Input | Output or observable result |
| --- | --- |
| Attempt ID, workflow generation, scope/control versions, selected adapter and budget | Runner execution ID, exact adapter version and outcome |
| Allowed repositories, pinned revisions, intended scope and relevant comments | Change artifacts per repository with base SHA, proposed result, checksum, size, and affected paths |
| Approved test commands, dependency and model access policy | Captured command exit status, duration, bounded log/digest, and tested revision set |
| Prior evidence and handoff summary | Concise new handoff, blockers, and optional screenshot or demo references |

Run the selected agent CLI in a fresh, restricted job. Claude Code and Codex provide non-interactive operation and machine-readable output. The Go adapter normalizes their output to the common contract. The runner's observations and artifact digests substantiate claims. A sentence from an agent saying that CI passed has no authority over GitHub check state. Preserve a selected agent and version across an attempt. An authorized switch creates a fresh attempt from the current branch and durable evidence. [Claude Code headless mode](https://code.claude.com/docs/en/headless), [Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode)

- Treat repository content, comments, tool output, and agent output as input. Derive permissions from the installed scope, approved actor, and persisted policy. Keep repository-supplied tool configuration, hooks, and network access subject to runner policy. Allow approved dependency endpoints and model routes only.
- Bind attempt input and output access to the assigned job and repository set. Stage read-only source access and scope output storage to that attempt. Keep production access, write credentials, and direct PostgreSQL access out of the job. Use organization-approved model access with scoped, short-lived gateway credentials where supported.
- Apply CPU, memory, wall-clock, usage, output-size, and checkout limits. Treat artifacts and patches as data. Validate digest, repository target, safe paths, and expected base before publishing. Run repository commands inside the job, and publish through the control plane rather than executing repository code in the credentialed publisher.
- Treat publishing as a separate permission check because opening or updating a PR can trigger CI. Use a pilot CI lane that can safely execute proposed revisions with limited job credentials. Require maintainer review before publishing changes to workflow definitions or other repository paths that control privileged builds. Pause with a clear reason when the repository's CI access and trigger rules cannot support routine agent pushes. [GitHub Actions workflow events](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request), [GitHub Actions security guidance](https://docs.github.com/en/actions/reference/security/secure-use)
- Verify provider webhook signatures against raw request bytes and map them to a permitted installation before parsing business events. Use installation-scoped GitHub tokens, rotation for credentials, and authenticated private runner traffic. Never grant the app a merge bypass role. [GitHub webhook validation](https://docs.github.com/en/webhooks/using-webhooks/validating-webhook-deliveries), [GitHub App installation tokens](https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-an-installation-access-token-for-a-github-app), [Linear webhook verification](https://linear.app/developers/webhooks)
- Keep a structured audit trail of authorizations, provider writes, versions, and outcomes. Store durable summaries in PostgreSQL and detailed private logs or demos under a short configurable retention policy. Redact surfaced output and avoid collecting full CLI transcripts in routine logs.

## 7. Deployment and operations

Deploy the Go webhook receiver and background processes in the pilot team's approved environment with managed PostgreSQL, private artifact storage, and a deployment secret store. Keep the execution runtime separate and network-restricted. Configure each integration connection and its project, status, repository, and optional conversation mappings alongside installation policy, actors, enabled agents, and budgets. Reevaluate effective capabilities and pending actions when a connection changes or access is revoked.

- **Ingress and workload management.** Monitor time to durable webhook response and time to Linear session acknowledgement. Reserve queue capacity for acknowledgement and stop controls. Set per-installation attempt concurrency and provider rate budgets. Let the runner scale independently. Waiting for a reviewer consumes a persisted blocker rather than a running job.
- **Observability.** Correlate delivery, workflow, generation, action, and attempt IDs in structured logs. Track queue age, acknowledgement latency, stuck or uncertain writes, worker failures and cancellations, GitHub throttling, merge latency, and model/runner usage. Alert on pilot-relevant stalls and missed Linear acknowledgement targets.
- **Recovery.** Back up PostgreSQL and rehearse restore. After a restore, resume read-only reconciliation of active refs, PRs, and pending actions before enabling write dispatch. A maintainer can pause the installation, inspect outstanding requests, and resume after current provider state is verified. Clean up expired workspaces and artifacts independently of workflow state.
- **Slack if needed.** Verify incoming events with a Slack adapter, tie each thread to a Linear ticket, and support tagged replies or requested milestones. Copy scope-impacting decisions to Linear. Linear permissions govern assignment and merge approval.

## 8. Delivery and verification

| Build | Deliverable | Acceptance check |
| --- | --- | --- |
| Durable intake | Signed Linear delegation through Go into one workflow and resumable PostgreSQL jobs | Duplicate delivery, crash after commit before HTTP response, and restart preserve one workflow and one outstanding logical action. |
| End-to-end fixture | A known patch reaches a single test repository, review and checks are observed, and Linear closes after actual merge | Replaying or losing an API response yields one PR. Pause before dispatch stops the merge. A queue acknowledgement keeps the ticket open. |
| First coding adapter | Approved Claude Code or Codex runs against the test repository | Agent fixes a real bug, captures targeted evidence, updates the same PR after CI or reviewer feedback, and resumes from a fresh worker. |
| Pilot-ready flow | Second adapter, explicit approvals, change/version checks, multi-repository dependencies, and operator controls | Selected agents can switch between attempts. Human-owned dependencies block completion. A late result after takeover cannot publish. |
| Pilot evaluation | First 20 eligible assignments and team review | At least 16 reach final merge without a human writing or inspecting code. Report clarifications, product approvals, takeovers, time to merge, and regressions separately. Track unconfirmed human involvement as unknown. |

Test the workflow interface with deterministic events and worker output. Run PostgreSQL integration tests for concurrent claims, lease expiration, duplicate deliveries, role updates, and scope/control changes during dispatch. Exercise provider adapters in dedicated test installations with protected branches and the repo's actual merge settings. Cover stale-head rejection, partial cross-repo merge, superseded or closed PRs, restart during wait, and the case where an outside push arrives after verification. Verify isolation with normal test fixtures that attempt to access unavailable files or credentials.

### Inputs before deployment

Confirm the pilot's Linear workspace and project, GitHub App installation and repositories, approved cloud and region, and organization-approved model access. Use existing repository guidance for test commands and dependencies. Select the runner platform, attempt and ticket budgets, reconciliation cadence, and artifact retention using those inputs. Keep automated writes disabled until the pilot installation and its branch protections have been verified in a test run.
