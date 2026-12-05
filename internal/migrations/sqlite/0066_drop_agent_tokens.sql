-- agent_tokens (0063) are gone: the hub's OAuth MCP at /mcp replaces the local
-- paymux-mcp agent and its bearer tokens.
DROP INDEX agent_tokens_user;
DROP TABLE agent_tokens;
