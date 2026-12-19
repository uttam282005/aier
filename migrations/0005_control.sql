-- A paused workflow keeps its change and PR; resuming picks up from them.
ALTER TABLE workflows DROP CONSTRAINT workflows_lifecycle_check,
    ADD CONSTRAINT workflows_lifecycle_check CHECK (lifecycle IN
        ('intake', 'active', 'paused', 'suspended', 'completing', 'completed', 'redirected', 'cancelled'));
