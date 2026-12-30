-- PostgreSQL cannot drop an enum value; end any run still using it.
UPDATE runs SET status = 'discarded' WHERE status = 'awaiting_approval';
ALTER TABLE stacks DROP COLUMN IF EXISTS pr_run_mode;
