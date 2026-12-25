ALTER TABLE tasks ADD COLUMN entry_id TEXT REFERENCES investigation(id) ON DELETE SET NULL ON UPDATE CASCADE;
CREATE INDEX tasks_entry ON tasks (entry_id);
