ALTER TABLE investigation ADD COLUMN number INTEGER NOT NULL DEFAULT 0;
UPDATE investigation SET number = (
	SELECT COUNT(*) FROM investigation other
	WHERE other.case_id = investigation.case_id AND other.rowid <= investigation.rowid
);
CREATE UNIQUE INDEX investigation_number ON investigation (case_id, number);
