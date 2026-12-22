-- Fork-owned migration (fork_NNN_ namespace, see FORK_MAINTENANCE.md).
-- Adds per-group smart routing strategy override while defaulting existing
-- groups to 'inherit' so global scheduling configuration takes effect cleanly.
ALTER TABLE groups
    ADD COLUMN IF NOT EXISTS fork_routing_strategy VARCHAR(32) NOT NULL DEFAULT 'inherit';

DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM pg_constraint
        WHERE conrelid = 'groups'::regclass
          AND conname = 'groups_fork_routing_strategy_check'
    ) THEN
        ALTER TABLE groups
            ADD CONSTRAINT groups_fork_routing_strategy_check
            CHECK (fork_routing_strategy IN ('inherit', 'priority', 'smart_within_priority', 'smart_global'));
    END IF;
END $$;
