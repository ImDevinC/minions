ALTER TABLE minion_pilot_runs
    ADD COLUMN IF NOT EXISTS pending_clarification_answer text NOT NULL DEFAULT '';
