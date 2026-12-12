-- Missing-state guard (SEC-10, D-07).
--
-- A stack that has recorded state versions but no state object reads as an
-- error (HTTP 409), never as empty state: applying against nothing recreates
-- or orphans real infrastructure. A deliberate DELETE of the state is the one
-- way to start fresh, so it records the moment it happened here (and in the
-- audit log as state.purged). While state_purged_at is set, an empty read is
-- allowed. The next successful state write clears it, which re-arms the guard.
-- state_versions rows are never deleted: the history stays visible.
ALTER TABLE stacks
    ADD COLUMN IF NOT EXISTS state_purged_at TIMESTAMPTZ;
