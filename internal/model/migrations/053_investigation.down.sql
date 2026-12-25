DROP INDEX tasks_entry;
ALTER TABLE tasks DROP COLUMN entry_id;
DROP TABLE investigation_links;
DROP TABLE investigation;
DELETE FROM comments WHERE kind = 'investigation';
DELETE FROM custom_attributes WHERE entity = 'Investigation';
DELETE FROM value_list_items WHERE category IN ('InvestigationKinds', 'InvestigationPriorities', 'InvestigationConfidences', 'InvestigationOutcomes');
