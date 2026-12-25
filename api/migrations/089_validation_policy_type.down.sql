-- PostgreSQL cannot remove an enum value without rebuilding dependent columns.
-- Keep the unused validation value on downgrade, as with approval policies.
SELECT 1;
