ALTER TABLE minion_pilot_runs
    ADD COLUMN IF NOT EXISTS commit_subject text NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS change_summary text NOT NULL DEFAULT '';
