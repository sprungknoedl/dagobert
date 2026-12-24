-- MCP keys are bound to a user and act with that user's permissions. Existing
-- ones have no user to bind to, so they go, along with the shared '<mcp>'
-- principal and its role.
DELETE FROM api_keys WHERE type = 'MCP';
ALTER TABLE api_keys ADD COLUMN user_id TEXT REFERENCES users(id) ON DELETE CASCADE ON UPDATE CASCADE;

DELETE FROM policies WHERE ptype = 'p' AND v0 = 'role::MCP';
DELETE FROM policies WHERE ptype = 'g' AND v0 = '<mcp>';
DELETE FROM users WHERE id = '<mcp>';

-- any signed-in principal may reach /mcp; the endpoint itself only accepts MCP
-- keys, and every tool call is checked against the key's user
INSERT INTO policies (ptype, v0, v1, v2) VALUES ('p', '*', '/mcp', '*');
