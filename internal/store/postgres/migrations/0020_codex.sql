-- OpenAI Codex CLI uses the model selected by its current CLI release unless
-- the user explicitly chooses one. API-key credentials are proxied by the
-- Codex adapter and are usage-billed through the OpenAI API account.
INSERT INTO agents (id, name) VALUES ('codex', 'OpenAI Codex');

INSERT INTO models (id, agent_id, family, name, is_default, zdr)
VALUES ('auto', 'codex', 'auto', 'Auto (Codex default)', true, false);

UPDATE agents SET default_model_id = 'auto' WHERE id = 'codex';
