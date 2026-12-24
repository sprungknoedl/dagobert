-- Case Managers can do everything a User can, create cases and manage access to
-- the cases they can work on. The ACL handlers check access to the case itself.
INSERT INTO policies (ptype, v0, v1) VALUES ('g', 'role::Case Manager', 'role::User');
INSERT INTO policies (ptype, v0, v1, v2) VALUES
	('p', 'role::Case Manager', '/cases/new', '*'),
	('p', 'role::Case Manager', '/settings/cases/*', '*');
