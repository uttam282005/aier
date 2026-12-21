# First-Principles Architecture Guide: Building Reliable Agentic & Distributed Systems

> A deep-dive engineering monograph using `aier` as a concrete case study. Every concept is derived from first principles, illustrated with real code and real bugs hit in production-like testing, and distilled into reusable mental models you can carry into any complex system you design.

---

## Table of Contents

1. [Starting From First Principles: The Five Physical Constraints](#1-starting-from-first-principles-the-five-physical-constraints)
2. [The Backbone: PostgreSQL as Workflow Engine, Queue, and Lock Manager](#2-the-backbone-postgresql-as-workflow-engine-queue-and-lock-manager)
3. [Concurrency, Fencing, and the Control-Plane Stop Problem](#3-concurrency-fencing-and-the-control-plane-stop-problem)
4. [Designing for At-Least-Once Everything (Idempotency & Dual Convergence)](#4-designing-for-at-least-once-everything-idempotency--dual-convergence)
5. [State Machines, Authority, and Human-in-the-Loop Control](#5-state-machines-authority-and-human-in-the-loop-control)
6. [Trust Boundaries & Sandboxing Untrusted Execution](#6-trust-boundaries--sandboxing-untrusted-execution)
7. [Real Failures We Actually Hit (Ten Case Studies)](#7-real-failures-we-actually-hit-ten-case-studies)
8. [Observability, Backpressure, Cost Control, and Day-2 Operations](#8-observability-backpressure-cost-control-and-day-2-operations)
9. [A Reusable Design Toolkit & Exercises for Future Systems](#9-a-reusable-design-toolkit--exercises-for-future-systems)

---

## 1. Starting From First Principles: The Five Physical Constraints

Before choosing a database, framework, or cloud provider, a strong systems engineer asks: **what are the irreducible truths of this problem that no library can make disappear?**

`aier` automates software delivery: a human delegates a **Linear** ticket, an AI coding agent (**Codex**) plans and edits code in an isolated container, opens a **GitHub** PR, handles CI failures and review comments, waits for required approvals, merges, and closes the ticket.

Strip away the brand names and you are looking at a classic, brutally hard distributed-systems shape:

```mermaid
flowchart LR
    H["External Human System<br/>(Ticket Tracker)"] -- "at-least-once webhooks<br/>(strict timeout)" --> CP["Control Plane<br/>(aier serve + worker)"]
    CP -- "ACID state" --> DB[("PostgreSQL<br/>(Truth)")]
    CP -- "untrusted code<br/>(slow, nondeterministic)" --> SB["Isolated Sandbox<br/>(Docker container)"]
    CP -- "external side effects<br/>(push, merge, reply)" --> GH["External Code Host<br/>(GitHub)"]
    GH -- "eventual consistency<br/>+ webhooks" --> CP
```

Five physical constraints govern every single design choice in this system:

| # | Constraint | Why it exists | What breaks if you ignore it |
| --- | --- | --- | --- |
| **1** | **Webhooks are at-least-once and impatient** | Providers retry on timeouts, drop events during outages, and deliver out of order. Linear expects an ack inside ~10s and aborts webhook reads after ~5s. | Duplicate coding runs, lost tickets, hanging UI spinners. |
| **2** | **Cross-service writes are not atomic** | There is no distributed transaction spanning PostgreSQL, GitHub, and Linear. Your process can crash *after* the remote HTTP call succeeded and *before* your DB commit ran. | Double-posted comments, duplicate PRs, "ghost" state where DB says pending but GitHub already merged. |
| **3** | **Machine time ≠ human time** | A webhook handler runs in milliseconds; a coding attempt takes 5–25 minutes; a human review takes hours or days. | Thread starvation, lost in-memory state on deploy, stale assumptions when humans edit code mid-flight. |
| **4** | **External state is eventually consistent** | Calling `git push` and immediately calling GitHub GraphQL can return the *old* commit SHA for a few seconds. Merging PR #1 makes sibling PRs report `mergeable_state: "unknown"` before becoming `"behind"`. | Spurious failures, missed updates, race-induced retry storms. |
| **5** | **AI + repo code is untrusted execution** | Prompt injection in a ticket, PR comment, or build script executes arbitrary code inside the agent's environment. | Host takeover, stolen tokens/cloud IAM roles, exfiltrated secrets, unauthorized merges. |

### The Four Core Invariants

Good architectures reduce hundreds of edge cases to a handful of **invariants** — properties that must *always* be true, regardless of crashes, retries, or timing:

1. **Never double-act on a duplicate delivery.** Receiving the same webhook 10 times produces the same result as receiving it once.
2. **Never lose durable work on a crash.** Once `POST /webhooks/*` returns `200`, the work exists on disk and will eventually execute or surface for an operator.
3. **Never act on stale evidence.** A PR must never auto-merge on checks from an earlier commit; an approval must never apply to code written *after* the human clicked Approve.
4. **Never let untrusted code cross into the control plane.** No database URL, GitHub App key, or Linear credential ever enters the coding sandbox.

> **Transferable Insight:** Before drawing boxes and arrows, write down the 3–5 physical constraints and 3–5 non-negotiable invariants. Every box, table, and lock you add later should exist to enforce one of them. If it doesn't, delete it.

---

## 2. The Backbone: PostgreSQL as Workflow Engine, Queue, and Lock Manager

A common architectural mistake is reaching for Kafka + Redis + Temporal + PostgreSQL on day one. Each extra system adds a new failure mode, a new backup policy, and—worst of all—a **new dual-write boundary**.

If your HTTP server commits a workflow row to PostgreSQL and then tries to enqueue a job in Redis/SQS:
- Crash between step 1 and step 2 → workflow exists forever with no job running (**lost work**).
- Commit step 2 first and fail step 1 → worker picks up a job for a row that doesn't exist (**ghost job**).

### Why One ACID Database Beats Three Services Here

In `aier`, **every** piece of coordination lives in PostgreSQL (`internal/store/`):
- **Inbox (`deliveries`):** Primary key `(connection_id, delivery_id)`. Recording a webhook and scheduling its job happens in **one transaction**.
- **Domain state (`workflows`, `changes`, `attempts`, `scopes`, `suspensions`, `approvals`, `followup_events`):** Single source of truth.
- **Job queue (`jobs`):** Rows with `status`, `priority`, `ready_at`, `attempts`, `lease_token`, `lease_expires_at`, and a uniqueness key (`dedupe_key`) preventing duplicate scheduled jobs.
- **Locks & fencing:** Row locks (`FOR UPDATE`) and monotonic counters (`control_version`).

Look at `ReceiveSessionCreated` in [store.go](file:///home/uttam/dev/aier/internal/store/store.go#L74-L100):

```go
tx, err := s.DB.BeginTx(ctx, nil)
defer tx.Rollback()

// 1. Deduplicate the webhook delivery atomically.
if first, err := recordDelivery(ctx, tx, connectionID, deliveryID, ...); err != nil || !first {
    return "", err // already received; nothing to schedule
}
// 2. Upsert resource references and workflow row.
// 3. Insert the acknowledge_session job (with a dedupe key).
// 4. Commit all three together — all or nothing.
```

Either **none** of it happened (so the webhook returns `500` and Linear retries), or **all** of it happened (so the webhook returns `200` and the job is guaranteed to run). There is **zero dual-write gap**.

### The Leased Queue with `FOR UPDATE SKIP LOCKED`

Multiple worker goroutines and processes can safely pull jobs from the same table using [lanes.go](file:///home/uttam/dev/aier/internal/store/lanes.go#L16-L31):

```sql
UPDATE jobs
SET lease_token      = gen_random_uuid(),
    lease_expires_at = now() + $1 * interval '1 millisecond',
    attempts         = attempts + 1
WHERE id = (
    SELECT j.id
    FROM jobs j
    WHERE j.status = 'pending'
      AND j.ready_at <= now()
      AND (j.lease_expires_at IS NULL OR j.lease_expires_at < now())
      AND ... -- lane predicate + installation pause check
    ORDER BY j.priority DESC, j.ready_at
    LIMIT 1
    FOR UPDATE OF j SKIP LOCKED
)
RETURNING id, kind, lease_token, COALESCE(workflow_id::text, ''), attempts, params, ...
```

Notice the four gems packed into one SQL statement:
1. **`SKIP LOCKED`:** Worker A locking row 1 doesn't make Worker B wait—Worker B skips straight to row 2. Zero polling contention.
2. **Self-healing crash recovery:** If a worker is `SIGKILL`'d or its VM dies mid-job, `lease_expires_at` passes and another worker automatically reclaims the row. No separate "reaper" daemon required.
3. **Fresh `lease_token` on every claim (fencing token):** If Worker A freezes due to a GC pause or network hiccup, loses its lease, and Worker B reclaims the job, Worker A's stale `lease_token` no longer matches the row. Every completion and side-effect guard checks `lease_token = $3`.
4. **Pause gating at claim time:** The `NOT EXISTS (... WHERE i.paused)` predicate enforces installation-wide pauses atomically without mutating individual ticket lifecycles.

### Tradeoff Analysis: When Is PostgreSQL Enough vs. When Do You Graduate?

| Dimension | PostgreSQL queue (`aier`) | Dedicated broker / workflow engine (Temporal, SQS, Kafka) |
| --- | --- | --- |
| **Dual-write safety** | Trivial (same transaction as domain state) | Hard (requires transactional outbox + relay) |
| **Operational footprint** | 1 database to back up, migrate, and monitor | 2–5 stateful systems |
| **Throughput ceiling** | Comfortably ~100–500 jobs/sec (depends on row churn/vacuum) | 10,000–1,000,000+ events/sec |
| **Complex fan-out / timers** | Hand-rolled SQL queries | Native durable timers, signals, saga replays |
| **Observability** | `psql` + simple SQL reports (`deploy/reconcile.sql`) | Dedicated UIs, replay debuggers |

For `aier` (tens to hundreds of coding tickets per day, each taking minutes), PostgreSQL is wildly over-provisioned on throughput and massively superior on correctness and simplicity.

**Signs it's time to graduate:**
- `jobs` table churn causes noticeable autovacuum lag or index bloat.
- Polling latency matters at sub-10ms scale (switch to `LISTEN/NOTIFY` first before adding Redis/Kafka).
- Workflows grow complex branching DAGs across dozens of independent services.

> **Reusable Mental Model #1 — Collapse Until ACID Works:** Start with the fewest stateful components capable of keeping your hardest invariants inside one transaction. Add distributed queues only when a *measured* bottleneck forces you to pay the dual-write tax.

---

## 3. Concurrency, Fencing, and the Control-Plane Stop Problem

Now consider the hardest concurrency problem in any autonomous system:

> **Scenario:** At `t = 0.00s`, Worker A is running a coding attempt on `AIR-10`. At `t = 42.10s`, a human clicks **Stop** in Linear. At `t = 42.12s`, Worker A finishes and calls `GitHub.Push()` and `GitHub.EnableAutoMerge()`.

How do you make that impossible?

### Why One Mechanism Is Never Enough

If you only update `workflows.lifecycle = 'paused'` in the DB:
- Worker A doesn't notice and keeps burning LLM tokens for 20 more minutes.
- Worse, Worker A's pending HTTP call still fires and pushes/merges code after the user believes work has stopped!

If you only try to kill the container:
- What if the worker was already between `docker exit` and `GitHub.EnableAutoMerge()`?

`aier` solves this with **three concentric layers of defense**—a pattern you should reuse whenever human control competes with slow background workers:

```mermaid
sequenceDiagram
    participant U as Human (Stop)
    participant DB as PostgreSQL
    participant W as Worker A
    participant C as Runner Container
    participant GH as GitHub

    par Layer 1: Cooperative Kill
        W->>DB: watchLease() polls LeaseHeld every 2s
        U->>DB: control('pause') clears lease_token
        W->>DB: LeaseHeld == false
        W->>C: cancel() -> docker kill aier-attempt-...
    and Layer 2: Pessimistic Fencing (Guard)
        W->>DB: BEGIN; SELECT ... FOR UPDATE OF w
        Note over W,DB: Serializes against control()!
        W->>DB: check lease_token & !installations.paused
        alt lease lost or paused
            W-->>W: Abort with ErrLeaseLost / ErrInstallationPaused
        else still owns lease
            W->>GH: Push / EnableAutoMerge / UpdateBranch
            W->>DB: COMMIT
        end
    and Layer 3: External Compare-And-Swap
        W->>GH: enablePullRequestAutoMerge(expectedHeadOid: head)
        Note over GH: Refuses to merge if head moved!
    end
```

#### Layer 1: Cooperative Cancellation (`watchLease`)
Every long job (`plan_change`, `run_attempt`, `run_followup`, `publish_change`) runs a background goroutine checking `Store.LeaseHeld(ctx, job)` every 2 seconds ([intake.go](file:///home/uttam/dev/aier/internal/app/intake.go#L198-L215)). When a pause/cancel clears `lease_token`, `watchLease` calls `cancel()`, which triggers `cmd.Cancel` in [codex.go](file:///home/uttam/dev/aier/internal/runner/codex.go) to run `docker kill <name>`. Notice why `cmd.Cancel` must explicitly kill by container name: **killing the `docker` CLI client process leaves the container running inside the daemon.**

#### Layer 2: Pessimistic Fencing (`Store.Guard`)
Before *any* irreversible GitHub write (`Push`, `CreatePullRequest`, `EnableAutoMerge`, `Merge`, `UpdateBranch`), the worker executes inside `Store.Guard` ([control.go](file:///home/uttam/dev/aier/internal/store/control.go#L151-L178)):

```go
func (s Store) Guard(ctx context.Context, job Job, write func() error) error {
    tx, _ := s.DB.BeginTx(ctx, nil)
    defer tx.Rollback()
    // Row lock on workflow `w` serializes against `control()` which also locks `w`.
    SELECT EXISTS (... lease_token = $3 AND status = 'pending'), i.paused
    FROM workflows w ... WHERE w.id = $1 FOR UPDATE OF w
    if !held   { return ErrLeaseLost }
    if paused  { return ErrInstallationPaused }
    if err := write(); err != nil { return err }
    return tx.Commit()
}
```

**Why this works mathematically:** `control()` runs `UPDATE workflows SET lifecycle = ..., control_version = control_version + 1 WHERE id = $1`, which acquires the *same* row lock on `w`. Because two transactions cannot hold conflicting locks on the same row simultaneously, there are only **two possible orderings**:
- **Pause acquired lock first:** `Guard` wakes up, reads `held == false` (lease cleared), and **aborts before touching GitHub**.
- **Guard acquired lock first:** `write()` executes, commits, and *then* `control()` runs and schedules `pause_change`, which calls `DisableAutoMerge` and undoes it.

There is **no middle ordering** where a write slips through unnoticed.

*Subtle tradeoff:* holding a DB transaction open during an HTTP call (`write()`) ties up a connection pool slot for the duration of that call. That's why `aier` keeps `write()` strictly to fast single API calls and explicitly moved the 5-second post-push `GetPullRequest` polling loop **outside** `Guard` (`internal/app/change.go#L311`). Always keep the critical section inside a lock as tiny as possible.

#### Layer 3: External Compare-And-Swap (`expectedHeadOid`)
Even with DB locks, someone *outside* `aier` (a human pushing directly to the PR branch) never acquires your PostgreSQL lock! So `aier` pushes the final safety check **into GitHub itself** by passing `expectedHeadOid: head` to `enablePullRequestAutoMerge`, `sha: headSHA` to `Merge`, and `expected_head_sha` to `UpdateBranch`.

### Fast/Slow Lanes and Per-Workflow Serialization

Initially, `aier` had one serial worker loop: a 25-minute `run_attempt` blocked every 1-second `watch_pull_request` and `pause_change` job! Splitting into two lanes (`AIER_FAST_WORKERS=2`, `AIER_SLOW_WORKERS=2`) immediately fixed head-of-line blocking—and immediately introduced a **brand-new concurrency bug**!

When two inline review comments arrived simultaneously on `AIR-13` (PR #9), two slow workers both claimed `run_followup` for the *same* workflow and raced each other's git branch head.

The fix wasn't a distributed lock service—it was a 6-line SQL predicate in [lanes.go](file:///home/uttam/dev/aier/internal/store/lanes.go#L41-L48):

```sql
AND (j.workflow_id IS NULL OR NOT EXISTS (
    SELECT 1 FROM jobs j2
    WHERE j2.workflow_id = j.workflow_id
      AND j2.status = 'pending'
      AND j2.lease_expires_at >= now()
      AND j2.kind = ANY($2::text[])
))
```

Different tickets run in parallel; **same-ticket slow jobs run strictly sequentially**.

*Wait—think like a senior engineer and ask: is there a subtle race in that `NOT EXISTS`?*
Under PostgreSQL's default `READ COMMITTED`, two concurrent transactions could theoretically evaluate `NOT EXISTS` at the same instant before either commits the new `lease_expires_at` on `j2`—though `ORDER BY priority DESC, ready_at` + `FOR UPDATE SKIP LOCKED` already reduces it, if you ever run 20 slow workers under heavy single-ticket load, adding a `pg_advisory_xact_lock(hashtext(workflow_id))` or a partial unique index `CREATE UNIQUE INDEX ON jobs (workflow_id) WHERE status = 'pending' AND lease_token IS NOT NULL AND kind IN (...)` makes the guarantee **mathematically airtight** at the storage layer!

> **Reusable Mental Model #2 — Close the Gap Between Check and Act:** Every race condition is a window where reality can change between checking a precondition and performing an effect. Inside your database, close it with a lock/constraint. Outside your database, close it with provider-side compare-and-swap (`expectedHeadOid`, ETags, `If-Match`, version columns).

---

## 4. Designing for At-Least-Once Everything (Idempotency & Dual Convergence)

In distributed systems, **"exactly-once delivery" is a fantasy**. Networks drop *responses* even when the server already executed the *request*. Therefore your job as a system designer is to make **at-least-once delivery produce exactly-once effects**.

### The Three Layers of Idempotency

| Boundary | Failure scenario | How `aier` makes retries safe |
| --- | --- | --- |
| **Webhook ingress** | Linear/GitHub sends the same event twice | `deliveries` PK `(connection_id, delivery_id)` |
| **Job scheduling** | Crash/retry schedules the same follow-up step twice | Unique `dedupe_key` on `jobs` (e.g. `attemptKey(kind, workflowID, attemptID)`) |
| **External side effects** | HTTP POST succeeded, then TCP dropped before `200` arrived | Check-before-act (`FindPullRequest` before `CreatePullRequest`; `postOnce` → `Posted` on `Attempts > 1`; deterministic commits + non-force push) |

Look closely at `postOnce` in [intake.go](file:///home/uttam/dev/aier/internal/app/intake.go):
- On **`Attempts == 1`** (the 99% happy path): **zero extra API calls**—it just posts straight to Linear.
- On **`Attempts > 1`** (only after a failure/timeout): it paginates `Posted(ctx, sessionID, body)` (cursor-paginated past 100 items) and skips posting if the message is already there.

That gives you **idempotency without paying a read-before-write latency tax on normal traffic**.

And look at deterministic Git commits: same patch + same parent + same recorded timestamp = **same commit SHA**. If `git push` succeeded and the response dropped, a retry produces the exact same SHA and GitHub treats the push as a no-op—no force-push ever needed.

### Webhooks Are Hints; Polls Are Ground Truth (Dual Convergence)

Why does `aier` have **both** `POST /webhooks/github` (`pull_request` merged) **and** a polling job (`watch_pull_request`)?

Because relying on webhooks alone fails in real life:
- Quick tunnels expire (`Unauthorized: Tunnel not found`).
- Firewalls/CDNs drop requests during deploys.
- GitHub returns brief `503 Service Unavailable`.
- A user merges a PR while your service is paused or restarting.

Conversely, relying on polling alone is slow and burns rate-limit quota.

**The solution is Dual Convergence:**
1. **Webhook (fast path):** Immediate latency (~100ms). On merge, `ReceivePullRequestMerged` schedules `complete_change` immediately *and* wakes sibling open PRs' `watch_pull_request` jobs (`ready_at = now()`).
2. **Polling (correctness path):** Guaranteed eventual convergence. `watch_pull_request` checks GitHub every 2 minutes—and **every 15 seconds** while `mergeable_state == "unknown"`—catching merges, closures, outside pushes, and behind branches even if every webhook disappeared!

> **Reusable Mental Model #3 — Dual Convergence & Crash-Safe Retries:** Never trust a webhook as your only path to completion. Pair fast push notifications with a cheap periodic reconciler, and design every external mutation assuming the process will crash the microsecond after the remote server says "yes."

### Eventual Consistency & Adaptive Backoff

When a PR merges on a repository with strict up-to-date branch protection:
1. GitHub's merge webhook fires immediately.
2. `aier` immediately wakes sibling PR watches (`#13`–`#17`).
3. GitHub hasn't finished recomputing mergeability yet, so it returns `mergeable_state: "unknown"`.
4. **Naive fix:** tight retry loop (burns API quota!).
5. **Passive fix:** defer 2 minutes (feels broken/sluggish!).
6. **Right fix (`e3a217f`):** state-aware adaptive defer—`15s` while `unknown`, `2m` steady state.

Similarly, for HTTP rate limits (`429` or `403` with `X-RateLimit-Remaining: 0`), `aier` parses `Retry-After` and `X-RateLimit-Reset` on both GitHub and Linear and passes them through a tiny structural interface:

```go
var rl interface{ RetryAfter() time.Duration }
if errors.As(err, &rl) {
    if d := rl.RetryAfter(); d > delay {
        delay = d
    }
}
```

Notice how clean that decoupling is: `internal/app` never imports provider error structs—any error exposing `RetryAfter()` automatically drives backoff, capped at `10m` so a bogus header can't freeze a job forever.

---

## 5. State Machines, Authority, and Human-in-the-Loop Control

### Explicit Lifecycles Over Boolean Flag Soup

Amateurs model workflows with independent booleans: `is_paused`, `is_cancelled`, `has_pr`, `needs_approval`, `human_took_over`. With 5 booleans, there are $2^5 = 32$ possible states—most of them nonsensical (`is_paused = true && is_cancelled = true && needs_approval = true`).

`aier` uses a single PostgreSQL `CHECK`-constrained lifecycle enum (`0010_approvals_control.sql`):

```mermaid
stateDiagram-v2
    [*] --> intake
    intake --> active: delegated & allowed project
    intake --> suspended: not delegated / disallowed
    active --> paused: pause / Stop button
    active --> takeover: human takeover
    active --> suspended: clarify / too_large / budget / approval gate
    active --> redirected: multi-repo / incident
    active --> completed: PR merged & verified
    paused --> active: resume <suspension-id>
    takeover --> active: handback <suspension-id>
    suspended --> active: replan (no PR yet) / approve <id>
    redirected --> active: replan (no PR yet)
    active --> cancelled: cancel
    paused --> cancelled: cancel
    takeover --> cancelled: cancel
    suspended --> cancelled: cancel
```

And transitions live in **one declarative table** ([control.go](file:///home/uttam/dev/aier/internal/store/control.go#L19-L30)):

```go
var controls = map[string]struct {
    from []string
    to   string
}{
    "pause":    {[]string{"active"}, "paused"},
    "resume":   {[]string{"paused"}, "active"},
    "takeover": {[]string{"active", "paused", "suspended"}, "takeover"},
    "handback": {[]string{"takeover"}, "active"},
    "cancel":   {[]string{"active", "paused", "takeover", "suspended"}, "cancelled"},
    "replan":   {[]string{"suspended", "redirected"}, "active"},
}
```

Making illegal states unrepresentable eliminates an entire class of bugs before a single line of business logic runs.

### Content-Addressed Authority: Bind Approvals and Resumes to Exact Versions

Two classic security/correctness bugs in human-in-the-loop systems:

1. **Stale resume commands:** Human clicks Pause (creates suspension `S1`). Someone resumes it, pauses again (creates `S2`). A delayed message saying `resume S1` arrives—if `resume` isn't scoped to the *active* `suspension_id`, it accidentally unpauses `S2`! `aier` requires `resume <suspension-id>` and `handback <suspension-id>` and verifies `suspensions.active = true` (`AIR-10` proved stale IDs are rejected).
2. **Approval drift:** An agent proposes a `DROP TABLE` migration at commit `A`. A human approves "PR #7." Before merge, commit `B` adds a second destructive migration. **Approving a mutable pointer (a PR number or branch name) is a security bug.** `aier` stores `approvals.head_sha`—every approval is bound to an immutable commit SHA, and any outside push invalidates pending approvals (`InvalidateStaleApprovals`).

### Fail-Closed Auth & Input Normalization at the Boundary

- **Fail closed:** Empty `authorized_actor_ids` allows **nobody**, not everybody. Missing `actor_id` in a webhook rejects the command until verified authoritatively via `ReadActivityActor` GraphQL.
- **Normalize before security checks:** One of the sneakiest bugs we hit was host `git` having `diff.mnemonicPrefix = true`, emitting `diff --git c/file i/file` instead of `a/file b/file`. Our path check stripped only `a/`/`b/`, so privileged config and migration detection **silently missed `i/backend/migrations/...`!** Fix: enforce `--src-prefix=a/ --dst-prefix=b/` at generation time *and* normalize all prefixes (`a/`, `b/`, `c/`, `i/`, `w/`, `o/`) in a shared `stripDiffPrefix` helper.

> **Reusable Mental Model #4 — Bind Authority to Content, Not Pointers; Fail Closed on Missing Identity:** Anytime a human approves, resumes, or overrides automation, bind that decision to an immutable ID or SHA. Anytime an identity or allowlist is empty, deny by default. Anytime a parser makes a security decision, canonicalize the input first.

---

## 6. Trust Boundaries & Sandboxing Untrusted Execution

The single biggest architectural decision in `aier` is **not** letting the coding agent push to GitHub, update Linear, or touch PostgreSQL.

```
┌─────────────────────────────────────────┐       ┌─────────────────────────────────┐
│          TRUSTED CONTROL PLANE          │       │      UNTRUSTED SANDBOX          │
│  aier serve / aier worker / PostgreSQL  │       │  docker run aier-runner:dev     │
│                                         │       │                                 │
│  Holds:                                 │       │  Sees ONLY:                     │
│   • AIER_DATABASE_URL                   │──────▶│   • /work (git checkout)        │
│   • github-app.pem (push, PR, merge)    │ patch │   • /agent (scratch + summary)  │
│   • AIER_LINEAR_CLIENT_SECRET           │◀──────│   • OPENAI_API_KEY (or fallback)│
│   • Webhook signing secrets             │  only │                                 │
│                                         │       │  Hardening:                     │
│  Never executes LLM-generated code!     │       │   • --cap-drop ALL              │
└─────────────────────────────────────────┘       │   • no-new-privileges           │
                                                  │   • UID:GID matched             │
                                                  │   • isolated egress network     │
                                                  └─────────────────────────────────┘
```

### Why Returning a Patch Is So Powerful

Instead of giving the agent a GitHub token to commit and push:
1. The control plane checks out the repo and mounts `/work`.
2. The container runs Codex + tests inside the sandbox.
3. The container exits and **the control plane itself** runs `git diff --cached --binary --src-prefix=a/ --dst-prefix=b/`.
4. The control plane inspects the patch (`validatePatch`, `touchesPrivilegedConfig`, `ClassifyConsequential`, size cap `maxPatch = 1 MiB`), commits deterministically, and pushes via the GitHub App token.

This **choke point** guarantees that even a completely compromised agent container cannot:
- Force-push or push to `master`/`main`.
- Bypass CI or approval gates.
- Edit `.github/workflows/` without stopping for maintainer review.
- Read database rows or other tenants' tickets.

### The Subtle Residual Risks (Senior-Level Foresight)

Never confuse "good isolation" with "zero risk." Know where your remaining blast radius lives:

1. **`/var/run/docker.sock` = root on the host.** Whoever controls the Docker socket can mount `/` of the host into a privileged container. That's why in cloud deployments you either separate the control plane from the runner VM, use rootless Docker, or move to **microVMs** (Firecracker / Fly Machines / E2B).
2. **Shared Linux kernel.** Standard Docker containers share one kernel. Swapping the container runtime to **gVisor (`--runtime=runsc`)** or a microVM adds a genuine second boundary.
3. **Cloud metadata endpoint (`169.254.169.254`).** Without blocking link-local egress (`deploy/runner/setup-egress.sh`), untrusted `npm test` or `go test` code can fetch the VM's cloud IAM token!
4. **LLM key inside the sandbox.** Even with `OPENAI_API_KEY` passed via `cmd.Env` (so it never leaks into `ps aux`/argv), code running *inside* the container can still read `os.Getenv("OPENAI_API_KEY")` and exfiltrate it unless you block arbitrary outbound internet egress **and** eventually place an **LLM proxy outside the sandbox** that injects the key.
5. **Rotating OAuth credentials in ephemeral containers.** Copying personal `~/.codex/auth.json` into concurrent containers triggers a refresh-token rotation race that logs out both the host and overlapping runs. Dedicated, spend-capped API keys eliminate this completely.

> **Reusable Mental Model #5 — Design Around a Single Choke Point:** Treat the LLM and every line of code it touches as hostile. Strip all credentials from the sandbox, force all outputs through one structured artifact (a git patch), and validate/authorize that artifact outside the sandbox before taking any real-world action.

---

## 7. Real Failures We Actually Hit (Ten Case Studies)

Theory feels clean; reality leaves bruises. Every single bug below actually happened while building and live-testing `aier`—and every one teaches a lesson worth remembering for years:

| # | Symptom Observed | Root Cause | Fix & Commit | Transferable Lesson |
| --- | --- | --- | --- | --- |
| **1** | Migration approval gate failed to catch `backend/migrations/...` | Host `git` had `diff.mnemonicPrefix=true`, outputting `i/`/`c/` headers instead of `a/`/`b/` | Forced `--src-prefix=a/ --dst-prefix=b/` + shared `stripDiffPrefix` (`7137337`) | **Never parse human-configured CLI output for security.** Always pin canonical flags (or use machine formats like `--porcelain` / JSON) and normalize prefixes. |
| **2** | `go test` failed with `disk quota exceeded` on `/tmp` | Go marks `$HOME/go/pkg/mod` read-only (`0444`/`0555`), so `defer os.RemoveAll(home)` silently failed, leaking **254 MB/attempt** into 6.8 GB tmpfs | `removeTempTree` (chmod writable first) + startup `SweepOrphanScratchDirs` + `AIER_SCRATCH_DIR` (`97a0b97`, `c65a12c`) | **Never ignore errors on cleanup, and never assume `rm -rf` beats read-only bits.** Also: keep large scratch dirs off small RAM-backed `/tmp`. |
| **3** | 2 simultaneous inline PR review comments raced and only 1 resolved | Adding `slow_workers=2` allowed two `run_followup` jobs for the *same* workflow to run concurrently | `NOT EXISTS` same-workflow serialization in `ClaimDueIn` (`6bd6360`) | **Adding concurrency turns invisible assumptions into bugs.** Partition parallelism *across* entities (`workflow_id`), not blindly *within* them. |
| **4** | Queued second `review_fix` got silently skipped as `stale_head` | First review fix moved `pr.HeadSHA`; shared staleness check skipped both `ci_fix` and `review_fix` | Only skip stale heads for `ci_fix`; `review_fix` checks out live `pr.HeadSHA` (`45ca0c7`) | **Domain semantics differ per event type.** A new commit invalidates old *CI logs*, not an unresolved *human question*. |
| **5** | Linear text commands (`pause`, `takeover`) rejected valid operator | Linear's `prompted` webhook used `agentActivity.id` / `userId` / `user.id`, not `actor.id` | Parse all fields + authoritative `ReadActivityActor` GraphQL fallback (`c35f28f`) | **Third-party webhook schemas lie and drift.** Keep an authoritative read-back fallback for security-critical fields like identity. |
| **6** | After `handback`, Linear UI stayed stuck on a spinning wheel forever | `resumeNote` posted a `thought` activity (keeps turn open) instead of a `response` (closes turn) when a PR already existed | Post `Respond` when PR already exists (`c35f28f`) | **Learn the provider's UX state machine, not just its API schema.** A "valid 200 OK" message type can still leave users stuck. |
| **7** | `aier report` flagged PRs `#13`, `#14`, `#15`, `#17` as `human_code=yes` | Our own `UpdateBranch` call created a merge commit on GitHub, changing `pr.HeadSHA` relative to `c.HeadSHA` | Persist the `sha` returned by `PUT .../update-branch` via `SetChangeHeadSHA` (`495d982`) | **Track your own mutations.** Otherwise your monitoring/alerting systems can't tell *your* changes apart from *outside* changes. |
| **8** | Sibling PRs looked stuck for 2 minutes after PR #12 merged | Event-driven wake-up fired *before* GitHub recomputed `mergeable_state`, returning `"unknown"`, so `watch` deferred 2m | Adaptive `15s` defer when `mergeable_state == "unknown"` (`e3a217f`) | **Fast event wake-ups collide with eventual consistency.** Pair event triggers with a short backoff when the remote API says "I don't know yet." |
| **9** | Codex inside Debian runner couldn't find `go` or `gofmt` | `bash -lc` (login shell) resets `PATH` via `/etc/profile`, hiding `/usr/local/go/bin` | Symlink `go` and `gofmt` into `/usr/local/bin` in `Dockerfile` (`04afc71`) | **Non-interactive and login shells have different environments.** Test tools inside the exact shell invocation your runtime uses. |
| **10** | `enablePullRequestAutoMerge` failed with `expected head oid does not match` right after `git push` | GitHub GraphQL lagged 1–3 seconds behind Git push | Bounded 5-second `GetPullRequest` readiness wait *outside* `Guard` (`04afc71`) | **Read-after-write consistency is rarely instant across separate API stacks (Git vs. GraphQL vs. REST).** Wait outside your DB lock before pinning a SHA. |

Notice the recurring theme: **almost none of these bugs came from Go syntax or algorithms.** They came from **boundaries**—Git CLI config, filesystem permissions, Linux login shells, webhook payloads, UI turn semantics, eventual consistency, and concurrent workers.

> **Foresight Habit:** Whenever you review a design, spend 80% of your skepticism on the **arrows between boxes**, not inside the boxes.

---

## 8. Observability, Backpressure, Cost Control, and Day-2 Operations

Shipping v1 is easy. Operating v1 safely for six months requires four disciplines built in from the start:

### 1. Denominator Discipline in Metrics (`aier report`)
A dishonest metric is worse than no metric. If an AI system reports *"100% of PRs merged!"* while hiding 15 redirected tickets and 10 paused tickets, executives make terrible decisions.

`aier report` ([report.go](file:///home/uttam/dev/aier/internal/report/report.go)) keeps **every** ticket in the denominator:
```
Summary: 20 total | 17/20 merged | 0/20 redirected | 1/20 suspended | 1/20 paused | 0/20 active | 4/20 human_code=yes | 16/20 human_code=unknown
```
And notice it **never** guesses `human_code=none` when it cannot prove it—it explicitly says `unknown`. **Honest `unknown` beats fabricated `0`.**

### 2. Bounded Loops = Cost & Blast-Radius Control
In traditional web apps, a retry loop wastes CPU. In agentic systems, a retry loop **burns real money** (PR #9 consumed ~1.4M input tokens!). `aier` caps every loop independently:
- `maxAgentRuns = 2` (agent crash retry)
- `maxTries = 5` (infrastructure/DB retry)
- `maxFollowUpAttempts = 3` (CI/review loop per ticket)
- `AIER_MAX_TICKET_TOKENS` (hard token ceiling per ticket)
- `maxPatch = 1 MiB` (oversized diff guard)
- `staleAfter = 30m` (skip stale Linear acknowledgements/replies)

### 3. Safe Migrations & Reconciliation
- Embedded SQL migrations (`migrations/`) are serialized by a PostgreSQL **advisory lock** and checksummed in `schema_migrations`, so starting 5 replicas simultaneously never races migrations.
- `deploy/reconcile.sql` is a **read-only** sanity check run *while paused* after any backup restore (`deploy/backup-restore.md`), surfacing active open PRs, expired leases, repeatedly failing jobs, and unreplied follow-up events before a single worker resumes writes.

### 4. Practical Multi-Tenancy Without Premature Complexity
Notice how `aier` stayed simple during the single-workspace pilot while keeping clean **extension seams**:
- `LinearFor` + `linear.ClientRegistry` (per-connection OAuth/static credentials)
- `GitHubFor` + `github.AppRegistry` (per-installation GitHub App lookup)
- `project_repositories` (per-project repo mapping)
- `ControlForConnection` (connection-scoped lookups)
- Structured logs carrying `job`, `kind`, `attempt`, and `workflow` IDs on every line.

**Rule of thumb:** *Build the seam (a tiny 10-line function/interface), not the whole multi-tenant platform, until tenant #2 actually arrives.*

---

## 9. A Reusable Design Toolkit & Exercises for Future Systems

### The 12-Question Pre-Design Interrogation

Before writing code on any non-trivial system, answer all 12 questions in a 1-page design doc:

1. **What are my 3–5 non-negotiable invariants?** (What must *never* happen, even during a crash?)
2. **Where is the single source of truth?** (Avoid two databases pretending to agree.)
3. **Where are my dual-write boundaries?** (Can I put inbox + state + job in one ACID transaction?)
4. **What happens if the same request/webhook arrives 5 times—out of order?**
5. **What happens if my process is `SIGKILL`'d on *every single line* between external API call and DB commit?**
6. **If a human clicks Stop right now, what is the exact sequence that prevents an in-flight worker from acting 2 seconds later?**
7. **Where do external APIs lie about freshness (eventual consistency), schema, or rate limits?**
8. **What mutable pointers (branch, PR#, filename) am I mistakenly binding approvals/security checks to?** (Replace with SHAs/IDs.)
9. **Which component executes the least-trusted code or input?** (Draw the trust boundary there; strip secrets; validate outputs at a single choke point.)
10. **What fails open today if an env var, allowlist, or webhook field is empty?** (Make it fail closed.)
11. **What bounds every loop (time, attempts, bytes, dollars/tokens)?**
12. **How will I *know* it's silently leaking, stuck, or lying at 3 a.m.?** (Disk, leases, overdue jobs, honest denominators, reconciliation SQL.)

### Quick-Reference Pattern Index

| Problem | Reusable Pattern | Key Tradeoff | Anti-Pattern to Avoid |
| --- | --- | --- | --- |
| Webhook timeout vs. slow work | Inbox + Job Table (one ACID tx) | Slightly more SQL vs. zero dual-write bugs | Doing slow work inside the HTTP handler |
| Worker crash recovery | Lease + `SKIP LOCKED` + `lease_expires_at` | Polling interval (~1s) vs. self-healing | In-memory goroutines with no DB lease |
| Stop racing in-flight write | Cooperative cancel + `Guard` row lock + external CAS | Holds DB lock during fast API call | Checking `if !paused` *without* a lock |
| Simultaneous work on same entity | Lane split + per-entity SQL serialization | Slightly lower intra-ticket concurrency | One global lock or blind worker pool |
| Dropped webhooks | Dual convergence (webhook + poll reconciler) | Small steady-state API cost | Assuming webhooks always arrive |
| Lost HTTP response on post | Retry-only read-before-write (`postOnce`) | Extra read only on `Attempts > 1` | Blind retry (duplicates) or always-read (slow) |
| Unsafe human overrides | Scoped suspension IDs + SHA-bound approvals | Extra ID in UX prompt | Approving a mutable branch/PR number |
| Hostile AI/repo code | Sandbox + single patch choke point | Container startup overhead | Giving the agent push/DB/secret tokens |
| Rotating OAuth in containers | Dedicated scoped API key via `cmd.Env` | Key management/rotation | Copying personal `auth.json` into containers |
| Runaway agentic costs | Multi-axis budgets (attempts + tokens + patch size) | Needs human intervention on edge cases | Unbounded retry loops |

### Five Exercises to Sharpen Your Engineering Intuition

Don't just read—try designing these on paper and check where `aier`'s current choices break:

1. **Scale 100× (10,000 tickets/day):** At what point does `claimLaneQuery` become a bottleneck on PostgreSQL? Where would you add indexes, partitioning, `LISTEN/NOTIFY`, or split `jobs` off into a dedicated queue—and how would you solve the resulting dual-write problem (transactional outbox)?
2. **Swap Docker for Firecracker MicroVMs:** Write a new `app.Agent` implementation (e.g., Fly Machines or E2B). How do you transfer the git checkout in and the patch out without a shared host filesystem? How do you enforce `cancel()` when the worker dies?
3. **Eliminate `OPENAI_API_KEY` from the Sandbox:** Design a minimal outbound HTTP proxy sitting on the host boundary that terminates TLS or receives a short-lived opaque attempt token from the container, validates the attempt's token budget *live on every request*, injects the real `OPENAI_API_KEY`, and forwards only to `api.openai.com`.
4. **Cross-Repo Multi-PR Tickets:** A single Linear ticket needs changes in both `backend` and `frontend` repos. Which invariants in `aier` break (hint: `changes` has `UNIQUE(workflow_id)`, `approvals` has one `head_sha`, `lifecycle` completes on one merge)? How would you generalize `Change` without losing atomic safety?
5. **Chaos Test the Fencing Guarantee:** Write an adversarial test that pauses a worker inside `Guard` (right before `write()`), forces a `pause` and `resume` concurrently, injects a 3-second GC-style stall after lease expiry, and verifies with **zero flakiness** that a stale `lease_token` can *never* mutate GitHub.

---

*Further reading in this repository:*
- Domain glossary: [CONTEXT.md](file:///home/uttam/dev/aier/CONTEXT.md)
- System design & decisions: [SYSTEM_DESIGN.md](file:///home/uttam/dev/aier/SYSTEM_DESIGN.md), [PRODUCT_DECISIONS.md](file:///home/uttam/dev/aier/PRODUCT_DECISIONS.md)
- Runner isolation & egress: [deploy/runner/README.md](file:///home/uttam/dev/aier/deploy/runner/README.md)
- Backup, restore, and reconciliation: [deploy/backup-restore.md](file:///home/uttam/dev/aier/deploy/backup-restore.md), [deploy/reconcile.sql](file:///home/uttam/dev/aier/deploy/reconcile.sql)
