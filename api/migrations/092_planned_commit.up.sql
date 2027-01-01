-- The commit the runner planned, reported before any repository code runs.
-- The apply phase checks out this commit.
ALTER TABLE runs ADD COLUMN planned_commit TEXT;
