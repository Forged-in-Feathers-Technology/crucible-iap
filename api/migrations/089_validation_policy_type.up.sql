-- Validation has a dedicated evaluator but its policy type was never added.
ALTER TYPE policy_type ADD VALUE IF NOT EXISTS 'validation';
