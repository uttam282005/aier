# AI engineer

The AI engineer takes ownership of delegated engineering work from a ticket tracker through verified merge in a code host.

## Language

**Ticket workflow**:
The work associated with a single ticket delegated to the AI engineer, across its coding attempts, decisions, and change requests.

**Integration connection**:
An organization's authorized connection to a particular tracker, code host, or messaging app, with an explicit resource scope.

**Ticket conversation**:
A provider conversation that carries context or progress for a ticket workflow.

**Agent Session**:
Linear's representation of a ticket conversation with the AI engineer. One workflow can have several Agent Sessions.

**Accepted scope**:
The intended behavior and acceptance criteria the ticket workflow is committed to delivering.

**Coding attempt**:
A bounded period of work by the selected coding agent on identified repository revisions.

**Required change request**:
A pull request or merge request whose merge is needed to deliver the accepted scope. It can be owned by the agent or a human.

**Blocker**:
A condition that prevents a particular part of the ticket workflow from progressing, such as a missing product decision or a pending prerequisite pull request.

**Approval request**:
A specific decision sent to an authorized human through the ticket tracker about a consequential change or an identified gap in verification.

**Verification evidence**:
An observed result that shows whether a specified revision satisfies an acceptance criterion.

**Takeover**:
Transfer of responsibility for advancing a ticket workflow from the AI engineer to an authorized human until the work is handed back.
