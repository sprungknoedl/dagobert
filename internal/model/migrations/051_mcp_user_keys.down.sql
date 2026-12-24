DELETE FROM policies WHERE ptype = 'p' AND v0 = '*' AND v1 = '/mcp' AND v2 = '*';
INSERT INTO users (id, login, name, email, role) VALUES ('<mcp>', '<mcp>', 'MCP', 'mcp@dagobert', 'MCP');
INSERT INTO policies (ptype, v0, v1) VALUES ('g', '<mcp>', 'role::MCP');
INSERT INTO policies (ptype, v0, v1, v2) VALUES ('p', 'role::MCP', '/mcp', '*');

DELETE FROM api_keys WHERE type = 'MCP';
ALTER TABLE api_keys DROP COLUMN user_id;
