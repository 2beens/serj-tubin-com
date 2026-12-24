-- Existing databases. db_schema.sql already creates this column on a fresh install.
ALTER TABLE public.exercise ADD COLUMN IF NOT EXISTS idempotency_key TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS exercise_idempotency_key_key ON public.exercise (idempotency_key);
