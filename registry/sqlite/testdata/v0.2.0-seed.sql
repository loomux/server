-- A v0.2.0 database (schema version 19), as production holds it: the
-- v0.1.0 rows (v0.2.0 changed no table shape but credentials' unique
-- index) and the vault, which v0.2.0 shipped (LOOM-134). The credential
-- values are encrypted under the test's master key (32 bytes of 7):
-- "upgrade-test-value" (cr-1, unscoped) and "upgrade-test-value-scoped"
-- (cr-2). Raw SQL on purpose: it never changes with the
-- code (TestUpgradeFromV020).
INSERT INTO targets (id, name, kind, host, user, ssh_key_ref, created_at, updated_at,
    workspace_root, permission_mode, purpose, allowed_agent_types, no_provision, no_shell, require_confirmation)
VALUES ('t-host-a', 'host-a', 'remote', 'host-a', 'orski', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
    '', 'auto', '', '[]', 0, 0, 0),
       ('t-work', 'workhost', 'remote', 'workhost', 'orski', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
    '', '', 'work', '["claude-code"]', 0, 1, 1);
INSERT INTO target_agents (target_id, agent_type, available, checked_at, path, version, auth_status)
VALUES ('t-host-a', 'claude-code', 1, CURRENT_TIMESTAMP, '/home/dev/.local/bin/claude', '2.1.289 (Claude Code)', 'logged_in');
INSERT INTO target_health (target_id, reachable, error, latency_ms, tmux_version, disk_free_bytes, probed_at)
VALUES ('t-host-a', 1, '', 287, 'tmux 3.4', 126990446592, CURRENT_TIMESTAMP);
INSERT INTO workspaces (id, name, path, target_id, git_remote, tags, description, capabilities, status,
    is_dynamic, last_used_at, rolling_summary, created_at, updated_at, status_reason)
VALUES ('w-1', 'e2e-loom56', '/home/dev/loomux-workspaces/e2e-loom56', 't-host-a', '', '["e2e"]', 'demo', '[]', 'idle',
    1, CURRENT_TIMESTAMP, 'created hello.txt', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ''),
       ('w-shell', 'shell@host-a', '/home/dev', 't-host-a', '', '["loomux:shell"]', '', '[]', 'idle',
    1, NULL, '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, '');
INSERT INTO tasks (id, workspace_id, kind, agent_type, tmux_session, status, conversation_id, created_at, updated_at,
    started_at, completed_at, reaped_at, command, exit_code, failure_reason, error_class, output_tail, attention)
VALUES ('k-agent', 'w-1', 'agent', 'claude-code', 'loomux-k-agent', 'completed', 'conv-1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
    CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL, '', NULL, '', '', '', ''),
       ('k-cmd', 'w-shell', 'command', '', 'loomux-k-cmd', 'completed', 'conv-1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
    CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, NULL, 'df -h', 0, '', '', 'Filesystem Size', ''),
       ('k-ask', 'w-1', 'agent', 'claude-code', 'loomux-k-ask', 'needs-attention', 'conv-2', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP,
    CURRENT_TIMESTAMP, NULL, NULL, '', NULL, '', '', '',
    '{"kind":"permission","title":"Bash command","detail":"rm x","options":[{"label":"Yes"},{"label":"No"}],"selected":0}');
INSERT INTO task_turns (id, task_id, user_message, agent_message, pane, created_at)
VALUES ('tt-1', 'k-agent', 'create hello.txt', 'Created hello.txt.', 'pane text', CURRENT_TIMESTAMP);
INSERT INTO dispatches (id, conversation_id, message, workspace_hint, idempotency_key, request_hash, status,
    reply, error, error_class, created_at, updated_at, started_at, finished_at, confirmation_id)
VALUES ('d-1', 'conv-1', 'how much disk is free on host-a?', '', 'idem-1', 'h1', 'succeeded',
    'I''d run this on host-a', '', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, ''),
       ('d-2', 'conv-1', 'yes', '', NULL, 'h2', 'succeeded',
    'Ran df -h on host-a', '', '', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, 'c-1');
INSERT INTO messages (id, conversation_id, task_id, role, content, created_at, dispatch_id, origin)
VALUES ('m-1', 'conv-1', NULL, 'user', 'how much disk is free on host-a?', CURRENT_TIMESTAMP, 'd-1', ''),
       ('m-2', 'conv-1', NULL, 'assistant', 'I''d run this on host-a', CURRENT_TIMESTAMP, 'd-1', 'personal'),
       ('m-3', 'conv-1', 'k-cmd', 'assistant', 'Ran df -h on host-a', CURRENT_TIMESTAMP, 'd-2', 'personal');
INSERT INTO confirmations (id, conversation_id, dispatch_id, kind, target_id, target_name, agent_type, command,
    workspace, git_remote, status, created_at, expires_at, resolved_at)
VALUES ('c-1', 'conv-1', 'd-1', 'run_command', 't-host-a', 'host-a', '', 'df -h', '', '', 'approved',
    CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
INSERT INTO sessions (id, token_hash, created_at, last_used_at)
VALUES ('s-1', 'hash-1', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
INSERT INTO credentials (id, name, workspace_id, agent_type, ciphertext, created_at, updated_at)
VALUES ('cr-1', 'GH_TOKEN', NULL, '', X'93bb3855e9abda343a4f0da03f0b0f0086d2cf233cd9f42427d005b3f4c74caf10275c0c7bfea1834f1c793644fe',
    CURRENT_TIMESTAMP, CURRENT_TIMESTAMP),
       ('cr-2', 'GH_TOKEN', 'w-1', 'claude-code', X'446205ce7b97f85a3ee1006a3763a210f8b814c9dcdd98f2648a18e33a33e764bd23d5a438f318ba72905ae55b9107f3dce8faa40d',
    CURRENT_TIMESTAMP, CURRENT_TIMESTAMP);
