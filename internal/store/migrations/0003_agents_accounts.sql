-- 0003_agents_accounts: agents and accounts live in the store, so adding one needs no daemon restart

CREATE TABLE agents (
  name       TEXT PRIMARY KEY,
  created_at TIMESTAMP NOT NULL
);

CREATE TABLE accounts (
  name        TEXT PRIMARY KEY,
  auth        TEXT NOT NULL CHECK (auth IN ('subscription', 'api_key')),
  secret_file TEXT NOT NULL,
  created_at  TIMESTAMP NOT NULL,
  updated_at  TIMESTAMP NOT NULL
);

CREATE TABLE agent_accounts (
  agent   TEXT NOT NULL REFERENCES agents(name) ON DELETE CASCADE,
  account TEXT NOT NULL REFERENCES accounts(name) ON DELETE CASCADE,
  PRIMARY KEY (agent, account)
);

CREATE INDEX idx_agent_accounts_account ON agent_accounts(account);

CREATE TABLE imports (
  name       TEXT PRIMARY KEY,
  applied_at TIMESTAMP NOT NULL
);
