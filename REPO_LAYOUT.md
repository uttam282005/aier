# AI engineer · Go repository layout

Use one Go module. The control plane runs the `aier` binary as an HTTP receiver or a background worker. The isolated environment runs a separate `aier-runner` binary from the same module. Introduce production directories when their first behavior lands in the [implementation plan](IMPLEMENTATION_PLAN.md).

## Target tree

```text
.
├── cmd/
│   ├── aier/                    # serve, worker, and migrate modes
│   └── aier-runner/             # isolated attempt entry point
├── internal/
│   ├── app/                     # intake and job handlers, transaction coordination
│   ├── config/                  # validated deployment and installation settings
│   ├── ingress/                 # HTTP delivery, result, and health handlers
│   ├── workflow/                # provider-neutral ticket, scope, change, and completion rules
│   ├── store/                   # PostgreSQL persistence and job leasing
│   ├── dispatch/                # authorized provider writes and reconciliation
│   ├── integrations/            # connection routing and resource references
│   │   ├── linear/               # ticket tracker adapter
│   │   ├── github/               # code host adapter
│   │   └── slack/                # optional ticket-linked messaging adapter
│   ├── execution/               # control-plane attempt contract and runner client
│   └── runner/                  # workspace setup, agent execution, evidence, and cleanup
│       ├── claudecode/           # Claude Code CLI adapter
│       └── codex/                # Codex CLI adapter
├── migrations/                  # ordered PostgreSQL schema migrations
├── test/
│   ├── integration/             # PostgreSQL transactions, leases, and adapter contracts
│   └── e2e/                     # fixture and test-installation ticket-to-merge scenarios
├── deploy/                      # pilot process, runner, and environment configuration
├── docs/
│   └── diagrams/                # Mermaid sources and editable Excalidraw board
├── CONTEXT.md
├── IMPLEMENTATION_PLAN.md
├── PRODUCT_DECISIONS.md
├── REPO_LAYOUT.md
├── SYSTEM_DESIGN.md
├── README.md                    # setup and contributor workflow
├── go.mod
└── go.sum
```

## Module seams

| Module | Interface and rules |
| --- | --- |
| `workflow` | Accepts typed events and observed facts. Returns the next ticket state and planned work. Owns decision logic and can run in a Go test with no provider clients or database. |
| `app` | Coordinates durable receipt and background processing. Reads current provider facts through adapters, calls the workflow, and commits state and follow-up work through the store. |
| `ingress` | Uses the registered route to resolve a connection and authenticate and normalize a delivery. Responds successfully only after durable receipt. |
| `store` | Owns transaction boundaries, delivery and action identities, job leases, and PostgreSQL queries. Stores opaque resource references scoped to an integration connection. Persists the outcomes of workflow rules. |
| `dispatch` | Claims or reconciles planned writes. Rechecks workflow control, current authority, and provider state before issuing a mutation. Calls the provider adapters for effects. |
| `integrations` | Resolves the configured connection using the ingress route or resource reference. Per-connection capabilities come after the pilot. The command wires its selected adapter through the separate interfaces owned by ingress, application, and dispatch. |
| `integrations/linear`, `integrations/github`, `integrations/slack` | Keep provider fields, credential handling, response parsing, rate-limit behavior, and effect probes inside their adapters. Emit normalized workflow facts. |
| `execution` | Starts, observes, or cancels a bounded attempt. Defines the input and evidence exchanged with the isolated runner. |
| `runner` | Sets up scoped checkouts, invokes the selected CLI adapter, captures evidence, and cleans up. The runner command depends on the attempt contract and runner modules, keeping the provider-write clients and database credentials in the control plane. |

The commands wire their dependencies. `workflow` is independent of storage, provider, and runner implementations. Keep tracker reads, code-host writes, message delivery, and webhook verification on the smallest interfaces their callers need. Start with the one CLI adapter chosen in Phase 0. The second adapter after the pilot must pass the same attempt contract tests.

## Adding an app adapter (after the pilot)

1. Add `internal/integrations/<provider>/` with native client calls, typed event normalization, and capability detection for its role. Put its incoming payload fixtures in that package's `testdata/` directory.
2. Register the adapter in `cmd/aier` and add a connection configuration with provider account, credential reference, resource scope, and mappings. Use the connection and opaque external IDs to route resources.
3. Apply the existing role contract tests to the adapter. Add fixtures for its identity format, authentication, idempotency probes, and unsupported operations. Run the common workflow test with the new adapter and the existing adapters for the other roles.

## When paths first appear

| Phase | Paths introduced |
| --- | --- |
| 0 | None. The feasibility experiment runs outside the service code. |
| 1 | `go.mod`, `README.md`, `cmd/aier/`, `internal/config/`, `internal/ingress/`, `internal/app/`, `internal/workflow/`, `internal/store/`, `internal/integrations/linear/`, `internal/dispatch/`, `migrations/`, and `test/integration/`. Add shared integration types as the first adapter needs them. |
| 2 | `internal/integrations/github/`, `cmd/aier-runner/`, `internal/execution/`, `internal/runner/`, the first approved CLI adapter, `test/e2e/`, and the change request tracking and action migrations |
| 3 | No new paths. Follow-up attempts extend the existing packages. |
| 4 | Approval records, plus the control handlers and tests in the existing packages |
| 5 | `deploy/`, and `internal/integrations/slack/` if the pilot requires it |
| After the pilot | The second CLI adapter, and PR dependency records when multi-PR delivery is built |

## Test placement

- Keep unit tests beside their packages as `*_test.go`. Store sanitized provider payloads under the owning package's `testdata/`. Test webhook handlers in process so fixture tests run without a listening socket.
- Put real PostgreSQL tests in `test/integration/`. Gate them on an explicit `AIER_TEST_DATABASE_URL` pointing to a disposable database. Exercise schema constraints, transaction rollback, parallel claims, expired leases, and idempotency there.
- Put workflow scenarios in `test/e2e/`. Use deterministic adapters for failure injection and a dedicated provider test installation for real merge behavior. Keep live provider credentials separate from the default test suite and uncommitted.
