CREATE TABLE investigation (
	id         TEXT NOT NULL PRIMARY KEY,
	case_id    TEXT NOT NULL,
	parent_id  TEXT,
	kind       TEXT NOT NULL,
	title      TEXT NOT NULL,
	priority   TEXT NOT NULL DEFAULT '',
	owner_id   TEXT,
	answer     TEXT NOT NULL DEFAULT '',
	confidence TEXT NOT NULL DEFAULT '',
	outcome    TEXT NOT NULL DEFAULT '',
	flagged    BOOLEAN NOT NULL DEFAULT 0,
	custom     TEXT NOT NULL DEFAULT '',

	FOREIGN KEY (case_id) REFERENCES cases(id) ON DELETE CASCADE ON UPDATE CASCADE,
	FOREIGN KEY (parent_id) REFERENCES investigation(id) ON DELETE SET NULL ON UPDATE CASCADE,
	FOREIGN KEY (owner_id) REFERENCES users(id) ON DELETE SET NULL ON UPDATE CASCADE
);
CREATE INDEX investigation_case ON investigation (case_id);
CREATE INDEX investigation_parent ON investigation (parent_id);

-- kind names the table of the linked record, so there is no foreign key on object_id
CREATE TABLE investigation_links (
	entry_id  TEXT NOT NULL,
	kind      TEXT NOT NULL,   -- events|assets|indicators|malware|evidences
	object_id TEXT NOT NULL,
	stance    TEXT NOT NULL,   -- supports|contradicts|context

	PRIMARY KEY (entry_id, kind, object_id),
	FOREIGN KEY (entry_id) REFERENCES investigation(id) ON DELETE CASCADE ON UPDATE CASCADE
);
CREATE INDEX investigation_links_object ON investigation_links (kind, object_id);

ALTER TABLE tasks ADD COLUMN entry_id TEXT REFERENCES investigation(id) ON DELETE SET NULL ON UPDATE CASCADE;
CREATE INDEX tasks_entry ON tasks (entry_id);

INSERT INTO value_list_items (id, category, rank, name, icon, state) VALUES
	(hex(randomblob(5)), 'InvestigationKinds', 0, 'Question', 'ph-question', ''),
	(hex(randomblob(5)), 'InvestigationKinds', 1, 'Hypothesis', 'ph-lightbulb', ''),
	(hex(randomblob(5)), 'InvestigationKinds', 2, 'Lead', 'ph-footprints', ''),
	(hex(randomblob(5)), 'InvestigationPriorities', 0, 'High', '', ''),
	(hex(randomblob(5)), 'InvestigationPriorities', 1, 'Medium', '', ''),
	(hex(randomblob(5)), 'InvestigationPriorities', 2, 'Low', '', ''),
	(hex(randomblob(5)), 'InvestigationConfidences', 0, 'High', '', ''),
	(hex(randomblob(5)), 'InvestigationConfidences', 1, 'Medium', '', ''),
	(hex(randomblob(5)), 'InvestigationConfidences', 2, 'Low', '', ''),
	(hex(randomblob(5)), 'InvestigationOutcomes', 0, 'Answered', '', ''),
	(hex(randomblob(5)), 'InvestigationOutcomes', 1, 'Supported', '', ''),
	(hex(randomblob(5)), 'InvestigationOutcomes', 2, 'Refuted', '', ''),
	(hex(randomblob(5)), 'InvestigationOutcomes', 3, 'Inconclusive', '', ''),
	(hex(randomblob(5)), 'InvestigationOutcomes', 4, 'Dropped', '', '');
