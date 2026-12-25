UPDATE value_list_items SET state = 'success' WHERE category = 'InvestigationOutcomes' AND state = '' AND name IN ('Answered', 'Supported');
UPDATE value_list_items SET state = 'error'   WHERE category = 'InvestigationOutcomes' AND state = '' AND name = 'Refuted';
UPDATE value_list_items SET state = 'warning' WHERE category = 'InvestigationOutcomes' AND state = '' AND name = 'Inconclusive';
