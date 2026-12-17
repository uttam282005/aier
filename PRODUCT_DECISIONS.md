# AI engineer product decisions

The v1 scope below was confirmed at the end of the product interview and narrowed for the pilot after the plan review on 2026-12-17. See [System design](SYSTEM_DESIGN.md) for the technical design and [Implementation plan](IMPLEMENTATION_PLAN.md) for the build order.

## Round 1 · First release

- **Product goal.** A teammate can assign engineering work, follow it where the team collaborates, and decide whether the result meets their intent without opening the code. The long-term ambition is to cover the coding work an engineer owns, including pull requests, review feedback, and conversations on tickets and in Slack.
- **Pilot audience.** Start with our own team or one team we can observe closely. Use real tickets from a repository where the team already knows what good work looks like.
- **Initial work.** Take on real bugs and small features, including tickets with incomplete descriptions. Ask on the ticket when a missing answer would materially change the behavior, then resume when the answer arrives.
- **Definition of done.** A ticket is complete when all pull requests required by that ticket have merged. The agent owns follow-through on CI failures, review feedback, and status updates. The v1 workflow ends at merge.
- **Human involvement.** Routine changes should require no human code inspection from day one. For consequential behavior, people can approve the change from the ticket using a description of what changed, verification evidence, and a demo when useful.
- **Integrations.** Start with Linear and GitHub. Use Linear for assignment, clarification, decisions, and status. Include Slack in v1 if the pilot team makes decisions there that the agent needs to act on.

## Round 2 · Assignment, authority, and completion

- **Assignment.** Assigning a ticket to the agent in the pilot Linear project starts work. The agent reads the ticket and discussion, posts what it intends to deliver, and starts when it has enough information. The intent update gives teammates a chance to correct course while work proceeds.
- **Work across repositories.** During the pilot, the agent owns tickets that need one pull request in one connected repository. It redirects a ticket that needs more repositories or pull requests, explains why in Linear, and the pilot report counts it as redirected. Multi-repository tickets, several required pull requests, and human-owned dependency pull requests come after the pilot. Keep the ticket open while its required pull request awaits merge.
- **Merge authority.** The agent can merge routine changes once CI passes and GitHub's required checks and reviews are satisfied, where repository rules permit it. It does so by enabling GitHub auto-merge for the verified commit, so GitHub enforces the repository rules at merge time. For consequential changes, obtain the ticket owner's or designated approver's decision in Linear. Existing GitHub review requirements still apply.
- **Evidence for decisions.** Show the user-visible behavior, acceptance criteria, and verification results in Linear. Include a screenshot or recording when it helps someone assess a visual change. Put the decision the agent needs next to the evidence.
- **Day-to-day judgment.** The agent can make reversible implementation choices, investigate failures, and address straightforward review feedback. Ask a focused question in Linear when the answer would change the intended behavior, authorized reviewers disagree, or access or an external dependency blocks progress. Resume when the blocker clears.
- **Steering and cancellation.** Teammates can leave feedback and the agent replies in the same thread. The ticket owner and designated maintainers can change scope, pause, or cancel. On cancellation, stop further actions and report which pull requests are open or already merged.

## Round 3 · Verification, exceptions, and pilot success

- **Intake boundaries.** Assess every assignment and explain any blocker in Linear. For oversized work, propose a smaller ticket for the owner to approve. Route incidents that need immediate action and production operations back to the team. A follow-up code fix can use the normal ticket workflow.
- **Verification before merge.** Require evidence tied to acceptance criteria, using a targeted test, a reproduction, or a manual check as appropriate. If an important behavior cannot be verified, explain the gap in Linear and ask the designated approver for a decision. Satisfy all required GitHub checks and reviews.
- **Review conversations.** Reply in the original thread with the change and how it was verified. Resolve routine threads once the requested change is made. Leave disagreements and requests for explicit sign-off open for the reviewer. Record decisions in Linear when they affect the ticket scope or acceptance criteria.
- **Required pull requests and scope changes.** Keep the ticket open while any accepted scope remains undelivered. If the required pull request is closed without merging, the agent can open a replacement and link it. Obtain the ticket owner's approval before dropping the requirement. Track a reversal of merged work, or a reopened ticket, as a new follow-up ticket.
- **Status updates.** Update Linear when work starts, when a pull request is ready, when a blocker or decision needs attention, and when all required pull requests merge. Keep implementation discussion in GitHub. Use Linear to show the current state and who needs to act.
- **Pilot checkpoint.** Use the first 20 eligible assignments as the initial sample. Aim for at least 16 to reach merge without a human writing or inspecting code. Count product clarifications and approvals separately. Also track time to merge, human takeovers, regressions, model cost, and redirected tickets.
- **Open decision: metric and review rules.** If the pilot repository's branch protection requires an approving human review, every pull request is inspected by a human and the target above cannot be met. Before building the service, either choose a repository or path without required human review for routine changes, or redefine the target, for example as "a human approved without requesting changes or writing code". Record the outcome here.

## Round 4 · Pilot setup, handoff, and expansion

- **Pilot setup.** A maintainer connects the Linear project and GitHub repositories, designates approvers, and confirms what the agent may merge. The agent follows existing repository guidance and CI checks. The pilot operates in Linear and GitHub, with Slack included under the conditions below.
- **Explicit approval.** Obtain an explicit decision in Linear before merging a change that breaks a public API, changes access or permissions, includes a data migration that transforms or deletes existing records, or removes user-facing behavior. Maintainers can add repository-specific approval rules. Ask again when the proposed work changes materially from what was approved.
- **Overlapping tickets.** Run independent tickets in parallel. If work depends on unmerged work from another ticket, or the changes would conflict, show a blocker in Linear and wait before merging. Verify the change again after the prerequisite merges.
- **Stalled work and takeover.** Retry failures that have a plausible recovery path. If the same blocker persists, pause and report the current pull requests, verification results, and the action a person must take. The ticket owner can resume or take over from Linear. A takeover suspends agent edits and merges until the work is explicitly handed back.
- **Slack behavior if included.** Respond when tagged in ticket-linked threads and post milestone updates there when requested. Record decisions that change scope or acceptance criteria in Linear. Use Linear for assignment and merge approval during the pilot.
- **Post-pilot priorities.** First address the failure mode that costs the pilot the most human time. Then expand to multi-repository tickets and multi-step features that require planning and coordination. Prioritize broader Slack support if the pilot shows decisions are being missed there. Decide separately whether to extend ownership to production rollout.

## Integration extensibility

- **Replaceable integrations.** Teams should be able to connect a different ticket tracker, code host, or messaging app independently. Keep the same workflow and completion rules across supported providers. The pilot builds only Linear and GitHub. It keeps provider details inside adapters and stores provider IDs scoped to their connection, so a second provider can be added later. Per-connection capabilities and cross-provider contract tests come when a second provider is real.
- **Coding agents.** The pilot uses one coding agent, Claude Code or Codex, chosen by the feasibility experiment that runs before the service is built. A second agent and switching agents between attempts come after the pilot.
