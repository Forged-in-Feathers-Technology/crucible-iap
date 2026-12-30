-- A pull request run waits here until someone allows its branch code to run.
ALTER TYPE run_status ADD VALUE IF NOT EXISTS 'awaiting_approval' AFTER 'queued';

-- off | approval | auto. Existing stacks get 'approval'.
ALTER TABLE stacks ADD COLUMN pr_run_mode TEXT NOT NULL DEFAULT 'approval'
    CHECK (pr_run_mode IN ('off', 'approval', 'auto'));
