-- LDP 新库专用，标识为 LDP2。历史库不参与此系列。
PRAGMA application_id = 0x4C445032;

CREATE TABLE agent_data_source_connection_test_receipts (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 256),
    operation TEXT NOT NULL CHECK (operation IN ('CLAIM', 'ACKNOWLEDGE', 'COMPLETE')),
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    connection_test_id TEXT NOT NULL REFERENCES data_source_connection_test_runs(connection_test_id),
    lease_id TEXT NOT NULL CHECK (length(lease_id) BETWEEN 1 AND 256),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    binding_digest TEXT NOT NULL CHECK (length(binding_digest) = 64),
    status TEXT NOT NULL CHECK (status IN (
        'LEASED', 'ACKNOWLEDGED', 'SUCCEEDED', 'FAILED', 'UNKNOWN', 'EXPIRED', 'INVALIDATED'
    )),
    expires_at TEXT NOT NULL,
    completed_at TEXT,
    created_at TEXT NOT NULL,
    PRIMARY KEY (agent_id, request_id),
    CHECK (
        (operation = 'CLAIM' AND status = 'LEASED' AND completed_at IS NULL)
        OR (operation = 'ACKNOWLEDGE' AND status = 'ACKNOWLEDGED' AND completed_at IS NULL)
        OR (
            operation = 'COMPLETE'
            AND status IN ('SUCCEEDED', 'FAILED', 'UNKNOWN', 'EXPIRED', 'INVALIDATED')
            AND completed_at IS NOT NULL
        )
    )
) STRICT, WITHOUT ROWID;

CREATE TABLE agent_data_source_connection_test_secret_resolution_receipts (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 256),
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    connection_test_id TEXT NOT NULL REFERENCES data_source_connection_test_runs(connection_test_id),
    lease_id TEXT NOT NULL CHECK (length(lease_id) BETWEEN 1 AND 256),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    binding_digest TEXT NOT NULL CHECK (length(binding_digest) = 64),
    status TEXT NOT NULL CHECK (status IN ('AUTHORIZED', 'RESOLVED', 'FAILED')),
    created_at TEXT NOT NULL,
    completed_at TEXT,
    PRIMARY KEY (agent_id, request_id),
    CHECK (
        (status = 'AUTHORIZED' AND completed_at IS NULL)
        OR (status IN ('RESOLVED', 'FAILED') AND completed_at IS NOT NULL)
    )
) STRICT, WITHOUT ROWID;

CREATE TABLE agent_enrollment_tokens (
    enrollment_id TEXT PRIMARY KEY,
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    token_digest BLOB NOT NULL UNIQUE CHECK (length(token_digest) > 0),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'CONSUMED', 'EXPIRED', 'REVOKED')),
    expires_at TEXT NOT NULL,
    consumed_at TEXT,
    consumed_by_agent_id TEXT,
    created_by TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    created_at TEXT NOT NULL
, environment_inspection_authorized INTEGER NOT NULL DEFAULT 0
    CHECK (environment_inspection_authorized IN (0, 1))) STRICT, WITHOUT ROWID;

CREATE TABLE agent_execution_poll_checks (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    task_type TEXT NOT NULL CHECK (task_type IN ('OBDUMPER_EXPORT','OBLOADER_NORMAL_IMPORT','OBLOADER_DIRECT_LOAD')),
    last_checked_at TEXT NOT NULL,
    PRIMARY KEY (agent_id,task_type)
) STRICT, WITHOUT ROWID;

CREATE TABLE agent_precheck_receipts (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 256),
    operation TEXT NOT NULL CHECK (operation IN ('CLAIM', 'ACKNOWLEDGE', 'COMPLETE')),
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    precheck_id TEXT NOT NULL REFERENCES precheck_runs(precheck_id),
    lease_id TEXT NOT NULL CHECK (length(lease_id) BETWEEN 1 AND 256),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    binding_digest TEXT NOT NULL CHECK (length(binding_digest) = 64),
    status TEXT NOT NULL CHECK (status IN ('LEASED', 'ACKNOWLEDGED', 'SUCCEEDED', 'FAILED', 'EXPIRED')),
    expires_at TEXT NOT NULL,
    completed_at TEXT,
    created_at TEXT NOT NULL,
    PRIMARY KEY (agent_id, request_id),
    CHECK (
        (operation = 'COMPLETE' AND completed_at IS NOT NULL AND status IN ('SUCCEEDED', 'FAILED', 'EXPIRED'))
        OR (operation = 'CLAIM' AND completed_at IS NULL AND status = 'LEASED')
        OR (operation = 'ACKNOWLEDGE' AND completed_at IS NULL AND status = 'ACKNOWLEDGED')
    )
) STRICT, WITHOUT ROWID;

CREATE TABLE agent_precheck_secret_resolution_receipts (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL CHECK (length(request_id) BETWEEN 1 AND 256),
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    precheck_id TEXT NOT NULL REFERENCES precheck_runs(precheck_id),
    lease_id TEXT NOT NULL CHECK (length(lease_id) BETWEEN 1 AND 256),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    binding_digest TEXT NOT NULL CHECK (length(binding_digest) = 64),
    status TEXT NOT NULL CHECK (status IN ('AUTHORIZED', 'RESOLVED', 'FAILED')),
    created_at TEXT NOT NULL,
    completed_at TEXT,
    PRIMARY KEY (agent_id, request_id),
    CHECK (
        (status = 'AUTHORIZED' AND completed_at IS NULL)
        OR (status IN ('RESOLVED', 'FAILED') AND completed_at IS NOT NULL)
    )
) STRICT, WITHOUT ROWID;

CREATE TABLE agents (
    agent_id TEXT PRIMARY KEY,
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    credential_digest BLOB NOT NULL CHECK (length(credential_digest) > 0),
    credential_revision INTEGER NOT NULL CHECK (credential_revision > 0),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'REVOKED', 'REPLACED')),
    protocol_version TEXT NOT NULL,
    boot_id TEXT,
    last_heartbeat_at TEXT,
    capacity_total INTEGER NOT NULL DEFAULT 1 CHECK (capacity_total = 1),
    capacity_used INTEGER NOT NULL DEFAULT 0 CHECK (capacity_used IN (0, 1)),
    facts_json TEXT CHECK (facts_json IS NULL OR json_valid(facts_json)),
    created_at TEXT NOT NULL,
    revoked_at TEXT, facts_revision INTEGER NOT NULL DEFAULT 0 CHECK (facts_revision >= 0), last_heartbeat_request_id TEXT, last_heartbeat_request_digest TEXT CHECK (
    last_heartbeat_request_digest IS NULL
    OR length(last_heartbeat_request_digest) = 64
), execution_worker_limit INTEGER NOT NULL DEFAULT 1 CHECK(execution_worker_limit BETWEEN 0 AND 1024), execution_workers_active INTEGER NOT NULL DEFAULT 0 CHECK(execution_workers_active BETWEEN 0 AND 1024), environment_inspection_authorized INTEGER NOT NULL DEFAULT 0
    CHECK (environment_inspection_authorized IN (0, 1)),
    UNIQUE (agent_id, node_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE audit_events (
    audit_event_id TEXT PRIMARY KEY,
    actor_type TEXT NOT NULL CHECK (actor_type IN ('SUBJECT', 'AGENT', 'SYSTEM')),
    actor_id TEXT NOT NULL,
    action TEXT NOT NULL CHECK (length(action) > 0),
    object_type TEXT NOT NULL CHECK (length(object_type) > 0),
    object_id TEXT,
    result TEXT NOT NULL CHECK (result IN ('SUCCEEDED', 'FAILED', 'DENIED')),
    request_id TEXT NOT NULL,
    safe_diff_json TEXT NOT NULL CHECK (json_valid(safe_diff_json)),
    occurred_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE audit_query_positions (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    audit_event_id TEXT NOT NULL UNIQUE REFERENCES audit_events(audit_event_id)
) STRICT;

CREATE TABLE auth_subjects (
    subject_id TEXT PRIMARY KEY,
    external_subject TEXT NOT NULL UNIQUE,
    display_name TEXT NOT NULL,
    account_status TEXT NOT NULL CHECK (account_status IN ('ACTIVE', 'DISABLED', 'UNKNOWN')),
    directory_revision TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    CHECK (length(subject_id) > 0 AND length(external_subject) > 0)
) STRICT, WITHOUT ROWID;

CREATE TABLE credential_revisions (
    credential_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    data_source_id TEXT NOT NULL REFERENCES data_sources(data_source_id),
    secret_type TEXT NOT NULL CHECK (secret_type = 'DATABASE_PASSWORD'),
    key_id TEXT NOT NULL CHECK (length(key_id) > 0),
    nonce BLOB NOT NULL CHECK (length(nonce) > 0),
    ciphertext BLOB NOT NULL CHECK (length(ciphertext) > 0),
    aad_json TEXT NOT NULL CHECK (json_valid(aad_json)),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'SUPERSEDED', 'REVOKED')),
    created_at TEXT NOT NULL,
    retired_at TEXT,
    PRIMARY KEY (credential_id, revision),
    UNIQUE (data_source_id, revision)
) STRICT, WITHOUT ROWID;

CREATE TABLE "data_source_connection_test_runs" (
    connection_test_id TEXT PRIMARY KEY CHECK (length(connection_test_id) BETWEEN 1 AND 256),
    data_source_id TEXT NOT NULL,
    creator_subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    connection_config_digest TEXT NOT NULL CHECK (length(connection_config_digest) = 64),
    credential_id TEXT NOT NULL CHECK (length(credential_id) BETWEEN 1 AND 256),
    credential_revision INTEGER NOT NULL CHECK (credential_revision > 0),
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    binding_agent_id TEXT NOT NULL CHECK (length(binding_agent_id) BETWEEN 1 AND 256),
    node_facts_revision INTEGER NOT NULL CHECK (node_facts_revision > 0),
    binding_digest TEXT NOT NULL CHECK (length(binding_digest) = 64),
    status TEXT NOT NULL CHECK (status IN (
        'PENDING', 'LEASED', 'SUCCEEDED', 'FAILED', 'UNKNOWN', 'EXPIRED', 'INVALIDATED'
    )),
    verification_source TEXT NOT NULL CHECK (verification_source IN ('G2_SYNTHETIC', 'AGENT_JDBC')),
    lease_id TEXT,
    lease_epoch INTEGER CHECK (lease_epoch IS NULL OR lease_epoch > 0),
    lease_expires_at TEXT,
    result_code TEXT CHECK (
        result_code IS NULL
        OR (length(result_code) BETWEEN 1 AND 128 AND result_code NOT GLOB '*[^A-Z0-9_]*')
    ),
    safe_summary_json TEXT CHECK (safe_summary_json IS NULL OR json_valid(safe_summary_json)),
    created_at TEXT NOT NULL,
    completed_at TEXT,
    valid_until TEXT, sys_credential_id TEXT CHECK (sys_credential_id IS NULL OR length(sys_credential_id) BETWEEN 1 AND 256), sys_credential_revision INTEGER CHECK (sys_credential_revision IS NULL OR sys_credential_revision > 0), sys_verification_status TEXT CHECK (
    sys_verification_status IS NULL
    OR sys_verification_status IN ('NOT_CONFIGURED', 'SUCCEEDED', 'FAILED', 'UNKNOWN')
), sys_result_code TEXT CHECK (
    sys_result_code IS NULL
    OR (length(sys_result_code) BETWEEN 1 AND 128 AND sys_result_code NOT GLOB '*[^A-Z0-9_]*')
), operation_kind TEXT NOT NULL DEFAULT 'CONNECTION_TEST'
    CHECK (operation_kind IN ('CONNECTION_TEST', 'EXPORT_OBJECT_CATALOG')), catalog_database TEXT, catalog_compatibility_mode TEXT
    CHECK (catalog_compatibility_mode IS NULL OR catalog_compatibility_mode IN ('MYSQL', 'ORACLE')), catalog_object_type TEXT
    CHECK (catalog_object_type IS NULL OR catalog_object_type IN ('TABLE', 'VIEW')), catalog_keyword TEXT, catalog_objects_json TEXT
    CHECK (catalog_objects_json IS NULL OR json_valid(catalog_objects_json)), catalog_truncated INTEGER NOT NULL DEFAULT 0
    CHECK (catalog_truncated IN (0, 1)), catalog_extended_object_type TEXT
    CHECK (catalog_extended_object_type IS NULL OR catalog_extended_object_type IN ('FUNCTION', 'PROCEDURE', 'SEQUENCE')), catalog_oracle_object_type TEXT
    CHECK (catalog_oracle_object_type IS NULL OR catalog_oracle_object_type IN ('PACKAGE', 'TRIGGER', 'SYNONYM', 'PUBLIC_SYNONYM', 'TYPE')),
    FOREIGN KEY (binding_agent_id, node_id)
        REFERENCES agents(agent_id, node_id),
    CHECK (
        (lease_id IS NULL AND lease_epoch IS NULL AND lease_expires_at IS NULL)
        OR (
            lease_id IS NOT NULL
            AND length(lease_id) BETWEEN 1 AND 256
            AND lease_epoch IS NOT NULL
            AND lease_expires_at IS NOT NULL
        )
    ),
    CHECK (
        (status IN ('PENDING', 'LEASED') AND completed_at IS NULL)
        OR (status IN ('SUCCEEDED', 'FAILED', 'UNKNOWN', 'EXPIRED', 'INVALIDATED') AND completed_at IS NOT NULL)
    )
) STRICT, WITHOUT ROWID;

CREATE TABLE data_sources (
    data_source_id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    normalized_name TEXT NOT NULL UNIQUE,
    environment TEXT NOT NULL CHECK (environment IN ('DEVELOPMENT', 'TEST', 'STAGING', 'PRODUCTION')),
    connection_kind TEXT NOT NULL CHECK (connection_kind IN ('OBSERVER_DIRECT', 'ODP', 'PUBLIC_CLOUD', 'LOGICAL_DATABASE')),
    compatibility_mode TEXT NOT NULL CHECK (compatibility_mode IN ('MYSQL', 'ORACLE', 'UNKNOWN')),
    host TEXT NOT NULL CHECK (length(host) > 0),
    port INTEGER NOT NULL CHECK (port BETWEEN 1 AND 65535),
    username TEXT NOT NULL CHECK (length(username) > 0),
    default_database TEXT,
    credential_id TEXT NOT NULL,
    current_credential_revision INTEGER NOT NULL CHECK (current_credential_revision > 0),
    state TEXT NOT NULL CHECK (state IN ('ENABLED', 'DISABLED', 'ARCHIVED')),
    revision INTEGER NOT NULL CHECK (revision > 0),
    last_test_status TEXT CHECK (last_test_status IS NULL OR last_test_status IN ('SUCCEEDED', 'FAILED', 'UNKNOWN')),
    last_tested_at TEXT,
    last_test_safe_summary_json TEXT CHECK (last_test_safe_summary_json IS NULL OR json_valid(last_test_safe_summary_json)),
    created_by TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
, cluster_name TEXT NOT NULL DEFAULT '' CHECK (length(cluster_name) <= 255), tenant_name TEXT NOT NULL DEFAULT '' CHECK (length(tenant_name) <= 255), last_test_source TEXT CHECK (
    last_test_source IS NULL
    OR last_test_source = 'AGENT_JDBC'
), sys_user TEXT, sys_credential_id TEXT, sys_credential_revision INTEGER CHECK (sys_credential_revision IS NULL OR sys_credential_revision > 0)) STRICT, WITHOUT ROWID;

CREATE TABLE "execution_claim_receipts" (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL,
    request_digest TEXT NOT NULL,
    grant_json TEXT NOT NULL CHECK(json_valid(grant_json)),
    PRIMARY KEY(agent_id, request_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE execution_events (
    event_id TEXT PRIMARY KEY,
    execution_id TEXT NOT NULL,
    lease_id TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    event_seq INTEGER NOT NULL CHECK (event_seq > 0),
    event_type TEXT NOT NULL CHECK (length(event_type) > 0),
    payload_json TEXT NOT NULL CHECK (json_valid(payload_json)),
    received_at TEXT NOT NULL,
    accepted INTEGER NOT NULL CHECK (accepted IN (0, 1)),
    rejection_code TEXT,
    UNIQUE (execution_id, event_seq),
    FOREIGN KEY (execution_id, lease_id, lease_epoch)
        REFERENCES execution_leases(execution_id, lease_id, lease_epoch)
) STRICT, WITHOUT ROWID;

CREATE TABLE execution_leases (
    lease_id TEXT PRIMARY KEY,
    execution_id TEXT NOT NULL REFERENCES task_executions(execution_id),
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    status TEXT NOT NULL CHECK (status IN ('ISSUED', 'ACKNOWLEDGED', 'ACTIVE', 'EXPIRED', 'RELEASED', 'REVOKED')),
    issued_at TEXT NOT NULL,
    acknowledged_at TEXT,
    expires_at TEXT NOT NULL,
    released_at TEXT,
    UNIQUE (execution_id, lease_epoch),
    UNIQUE (execution_id, lease_id, lease_epoch)
) STRICT, WITHOUT ROWID;

CREATE TABLE "execution_node_references" (
    node_id TEXT PRIMARY KEY
) STRICT, WITHOUT ROWID;

CREATE TABLE execution_nodes (
    node_id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    normalized_name TEXT NOT NULL UNIQUE,
    platform TEXT NOT NULL CHECK (platform IN ('WINDOWS_AMD64', 'LINUX_AMD64', 'LINUX_ARM64')),
    management_state TEXT NOT NULL CHECK (management_state IN ('ENABLED', 'DISABLED', 'MAINTENANCE', 'ARCHIVED')),
    allowed_roots_json TEXT NOT NULL CHECK (json_valid(allowed_roots_json)),
    tool_config_ref TEXT,
    revision INTEGER NOT NULL CHECK (revision > 0),
    created_by TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    environment_check_id TEXT,
    environment_check_status TEXT NOT NULL DEFAULT 'NOT_CHECKED' CHECK (environment_check_status IN ('NOT_CHECKED', 'PENDING', 'PASSED', 'FAILED')),
    environment_check_code TEXT CHECK (environment_check_code IS NULL OR environment_check_code IN ('TOOL_RUNTIME_READY', 'TOOL_RUNTIME_INVALID', 'TOOL_RUNTIME_UNAVAILABLE')),
    environment_check_facts_revision INTEGER,
    environment_check_requested_at TEXT,
    environment_check_completed_at TEXT,
    tool_home TEXT NOT NULL DEFAULT '',
    java_path TEXT NOT NULL DEFAULT '',
    execution_budget_policy_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(execution_budget_policy_json))
) STRICT, WITHOUT ROWID;

CREATE TABLE "execution_resource_allocations" (
    execution_id TEXT PRIMARY KEY REFERENCES task_executions(execution_id),
    heap_bytes INTEGER NOT NULL CHECK(heap_bytes > 0),
    budget_bytes INTEGER NOT NULL CHECK(budget_bytes >= heap_bytes),
    allocated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE execution_secret_resolution_receipts (
    agent_id TEXT NOT NULL REFERENCES agents(agent_id),
    request_id TEXT NOT NULL,
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    execution_id TEXT NOT NULL REFERENCES task_executions(execution_id),
    lease_id TEXT NOT NULL,
    lease_epoch INTEGER NOT NULL CHECK (lease_epoch > 0),
    envelope_digest TEXT NOT NULL CHECK (length(envelope_digest) = 64),
    status TEXT NOT NULL CHECK (status IN ('AUTHORIZED', 'RESOLVED', 'FAILED')),
    created_at TEXT NOT NULL,
    completed_at TEXT,
    PRIMARY KEY (agent_id, request_id),
    FOREIGN KEY (execution_id, lease_id, lease_epoch)
        REFERENCES execution_leases(execution_id, lease_id, lease_epoch)
) STRICT, WITHOUT ROWID;

CREATE TABLE export_config_templates (
    template_id        TEXT PRIMARY KEY CHECK (length(template_id) BETWEEN 1 AND 256),
    owner_subject_id   TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    display_name       TEXT NOT NULL CHECK (length(display_name) BETWEEN 1 AND 256),
    capability_version TEXT NOT NULL CHECK (length(capability_version) BETWEEN 1 AND 256),
    config_json        TEXT NOT NULL CHECK (json_valid(config_json)),
    config_fingerprint TEXT NOT NULL CHECK (length(config_fingerprint) = 64),
    source_task_id     TEXT REFERENCES tasks(task_id),
    created_at         TEXT NOT NULL,
    updated_at         TEXT NOT NULL,
    revision           INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0)
, task_type TEXT NOT NULL DEFAULT 'OBDUMPER_EXPORT'
    CHECK (task_type IN ('OBDUMPER_EXPORT', 'OBLOADER_NORMAL_IMPORT'))) STRICT, WITHOUT ROWID;

CREATE TABLE "export_drafts" (
    draft_id TEXT PRIMARY KEY,
    owner_subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    data_source_id TEXT NOT NULL,
    node_id TEXT REFERENCES "execution_node_references"(node_id),
    revision INTEGER NOT NULL CHECK (revision > 0),
    tool_version TEXT NOT NULL,
    metadata_version TEXT NOT NULL,
    capability_version TEXT NOT NULL,
    config_json TEXT NOT NULL CHECK (json_valid(config_json)),
    config_fingerprint TEXT CHECK (config_fingerprint IS NULL OR length(config_fingerprint) = 64),
    invalidation_json TEXT NOT NULL CHECK (json_valid(invalidation_json)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
, config_version TEXT NOT NULL DEFAULT 'v5', object_scope_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(object_scope_json)), content_selection_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(content_selection_json)), data_format_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(data_format_json)), output_config_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(output_config_json)), performance_config_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(performance_config_json)), filter_config_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(filter_config_json)), ddl_behavior_json TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(ddl_behavior_json)), source_task_id TEXT, source_derivation TEXT CHECK (
    source_derivation IS NULL OR source_derivation IN ('REBUILD_FROM_CONFIG', 'RERUN_FROM_SCRATCH')
), deleted_at TEXT, draft_kind TEXT NOT NULL DEFAULT 'OBDUMPER_EXPORT'
    CHECK (draft_kind IN ('OBDUMPER_EXPORT', 'OBLOADER_NORMAL_IMPORT', 'OBLOADER_DIRECT_LOAD'))) STRICT, WITHOUT ROWID;

CREATE TABLE log_batches (
    batch_id TEXT PRIMARY KEY,
    stream_id TEXT NOT NULL REFERENCES log_streams(stream_id),
    stream_epoch INTEGER NOT NULL CHECK (stream_epoch > 0),
    first_sequence INTEGER NOT NULL CHECK (first_sequence > 0),
    last_sequence INTEGER NOT NULL CHECK (last_sequence >= first_sequence),
    batch_digest TEXT NOT NULL CHECK (length(batch_digest) = 64),
    segment_id TEXT NOT NULL REFERENCES log_segments(segment_id),
    segment_offset_start INTEGER NOT NULL CHECK (segment_offset_start >= 0),
    segment_offset_end INTEGER NOT NULL CHECK (segment_offset_end >= segment_offset_start),
    gap_summary_json TEXT CHECK (gap_summary_json IS NULL OR json_valid(gap_summary_json)),
    received_at TEXT NOT NULL, policy_version TEXT NOT NULL DEFAULT 'unknown', parser_version TEXT NOT NULL DEFAULT 'unknown', record_count INTEGER NOT NULL DEFAULT 0 CHECK (record_count >= 0),
    UNIQUE (stream_id, stream_epoch, first_sequence)
) STRICT, WITHOUT ROWID;

CREATE TABLE log_query_positions (
    sequence INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id TEXT NOT NULL UNIQUE REFERENCES log_batches(batch_id) ON DELETE CASCADE
) STRICT;

CREATE TABLE log_segment_cleanup (
    segment_id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES tasks(task_id),
    storage_key TEXT NOT NULL,
    segment_state TEXT NOT NULL CHECK (segment_state IN ('OPEN', 'SEALED')),
    byte_length INTEGER NOT NULL CHECK (byte_length >= 0),
    content_digest TEXT,
    state TEXT NOT NULL CHECK (state IN ('DELETING', 'DELETED')),
    marked_at TEXT NOT NULL,
    deleted_at TEXT,
    CHECK ((state = 'DELETING' AND deleted_at IS NULL) OR (state = 'DELETED' AND deleted_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE log_segments (
    segment_id TEXT PRIMARY KEY,
    stream_id TEXT NOT NULL REFERENCES log_streams(stream_id),
    segment_ordinal INTEGER NOT NULL CHECK (segment_ordinal >= 0),
    storage_key TEXT NOT NULL CHECK (
        length(storage_key) > 0
        AND substr(storage_key, 1, 1) <> '/'
        AND instr(storage_key, ':') = 0
        AND instr(storage_key, '..') = 0
    ),
    first_sequence INTEGER NOT NULL CHECK (first_sequence > 0),
    last_sequence INTEGER CHECK (last_sequence IS NULL OR last_sequence >= first_sequence),
    byte_length INTEGER NOT NULL DEFAULT 0 CHECK (byte_length >= 0),
    content_digest TEXT CHECK (content_digest IS NULL OR length(content_digest) = 64),
    state TEXT NOT NULL CHECK (state IN ('OPEN', 'SEALED')),
    retain_until TEXT NOT NULL,
    created_at TEXT NOT NULL,
    sealed_at TEXT, record_count INTEGER NOT NULL DEFAULT 0 CHECK (record_count >= 0),
    UNIQUE (stream_id, segment_ordinal),
    CHECK ((state = 'OPEN' AND sealed_at IS NULL) OR (state = 'SEALED' AND sealed_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE log_streams (
    stream_id TEXT PRIMARY KEY,
    execution_id TEXT NOT NULL REFERENCES task_executions(execution_id),
    source_kind TEXT NOT NULL CHECK (source_kind IN ('STDOUT', 'STDERR', 'TOOL_FILE', 'AGENT_EVENT')),
    source_ref TEXT NOT NULL,
    stream_epoch INTEGER NOT NULL CHECK (stream_epoch > 0),
    expected_sequence INTEGER NOT NULL CHECK (expected_sequence > 0),
    collection_status TEXT NOT NULL CHECK (collection_status IN ('OPEN', 'CLOSED', 'FAILED')),
    integrity_status TEXT NOT NULL CHECK (integrity_status IN ('COMPLETE', 'GAPPED', 'UNKNOWN')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (execution_id, source_kind, source_ref, stream_epoch)
) STRICT, WITHOUT ROWID;

CREATE TABLE ordinary_log_retention_policy (
    policy_id TEXT PRIMARY KEY CHECK (policy_id = 'ordinary-task-logs'),
    retention_days INTEGER CHECK (retention_days BETWEEN 7 AND 365),
    revision INTEGER NOT NULL CHECK (revision > 0 AND revision < 9007199254740991),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT,
    CHECK ((retention_days IS NULL AND modified_by IS NULL AND modified_at IS NULL)
        OR (retention_days IS NOT NULL AND modified_by IS NOT NULL AND modified_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE platform_scheduling_candidate_policy (
    policy_id TEXT PRIMARY KEY CHECK (policy_id = 'candidate-order'),
    candidate_order TEXT NOT NULL CHECK (candidate_order IN ('EXISTING','ONLINE_FIRST')),
    revision INTEGER NOT NULL CHECK (revision > 0 AND revision < 9007199254740991),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT,
    CHECK ((revision = 1 AND candidate_order = 'EXISTING' AND modified_by IS NULL AND modified_at IS NULL)
        OR (revision > 1 AND modified_by IS NOT NULL AND modified_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE platform_scheduling_policy (
    policy_id TEXT PRIMARY KEY CHECK (policy_id = 'platform-executions'),
    max_concurrent_executions INTEGER CHECK (max_concurrent_executions BETWEEN 1 AND 1024),
    revision INTEGER NOT NULL CHECK (revision > 0 AND revision < 9007199254740991),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT,
    CHECK ((max_concurrent_executions IS NULL AND modified_by IS NULL AND modified_at IS NULL)
        OR (max_concurrent_executions IS NOT NULL AND modified_by IS NOT NULL AND modified_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE platform_scheduling_timing_policy (
    policy_id TEXT PRIMARY KEY CHECK (policy_id = 'execution-timing'),
    heartbeat_seconds INTEGER CHECK (heartbeat_seconds BETWEEN 60 AND 3600),
    startup_seconds INTEGER CHECK (startup_seconds BETWEEN 15 AND 3600),
    polling_seconds INTEGER CHECK (polling_seconds BETWEEN 1 AND 60),
    revision INTEGER NOT NULL CHECK (revision > 0 AND revision < 9007199254740991),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT,
    CHECK ((heartbeat_seconds IS NULL AND startup_seconds IS NULL AND polling_seconds IS NULL AND modified_by IS NULL AND modified_at IS NULL)
        OR ((heartbeat_seconds IS NOT NULL OR startup_seconds IS NOT NULL OR polling_seconds IS NOT NULL) AND modified_by IS NOT NULL AND modified_at IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE "precheck_runs" (
    precheck_id TEXT PRIMARY KEY,
    draft_id TEXT NOT NULL REFERENCES export_drafts(draft_id),
    draft_revision INTEGER NOT NULL CHECK (draft_revision > 0),
    config_fingerprint TEXT NOT NULL CHECK (length(config_fingerprint) = 64),
    data_source_id TEXT NOT NULL,
    credential_id TEXT NOT NULL,
    credential_revision INTEGER NOT NULL CHECK (credential_revision > 0),
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    agent_id TEXT REFERENCES agents(agent_id),
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'LEASED', 'SUCCEEDED', 'FAILED', 'EXPIRED', 'INVALIDATED')),
    lease_id TEXT,
    lease_epoch INTEGER CHECK (lease_epoch IS NULL OR lease_epoch > 0),
    lease_expires_at TEXT,
    result_json TEXT CHECK (result_json IS NULL OR json_valid(result_json)),
    integrity_status TEXT NOT NULL CHECK (integrity_status IN ('UNKNOWN', 'COMPLETE', 'INCOMPLETE')),
    valid_until TEXT,
    created_at TEXT NOT NULL,
    completed_at TEXT, node_facts_revision INTEGER NOT NULL DEFAULT 0 CHECK (node_facts_revision >= 0), binding_digest TEXT CHECK (binding_digest IS NULL OR length(binding_digest) = 64), binding_agent_id TEXT REFERENCES agents(agent_id), storage_credential_id TEXT, storage_credential_revision INTEGER CHECK (storage_credential_revision IS NULL OR storage_credential_revision > 0), sys_credential_id TEXT, sys_credential_revision INTEGER
    CHECK ((sys_credential_id IS NULL AND sys_credential_revision IS NULL)
        OR (sys_credential_id IS NOT NULL AND sys_credential_revision IS NOT NULL
            AND length(sys_credential_id) BETWEEN 1 AND 256 AND sys_credential_revision > 0)), check_kind TEXT NOT NULL DEFAULT 'EXPORT_PREFLIGHT'
    CHECK (check_kind IN ('EXPORT_PREFLIGHT', 'NORMAL_IMPORT_FILES', 'NORMAL_IMPORT_PREFLIGHT', 'DIRECT_LOAD_FILES', 'DIRECT_LOAD_PREFLIGHT')), input_manifest_json TEXT CHECK (input_manifest_json IS NULL OR json_valid(input_manifest_json)),
    direct_load_config_fingerprint TEXT CHECK (direct_load_config_fingerprint IS NULL OR (check_kind='DIRECT_LOAD_PREFLIGHT' AND length(direct_load_config_fingerprint)=64 AND direct_load_config_fingerprint NOT GLOB '*[^0-9a-f]*')),
    CHECK ((lease_id IS NULL AND lease_epoch IS NULL) OR (lease_id IS NOT NULL AND lease_epoch IS NOT NULL))
) STRICT, WITHOUT ROWID;

CREATE TABLE request_idempotency (
    subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    operation TEXT NOT NULL CHECK (length(operation) > 0),
    idempotency_key TEXT NOT NULL CHECK (length(idempotency_key) > 0),
    request_digest TEXT NOT NULL CHECK (length(request_digest) = 64),
    result_status INTEGER NOT NULL CHECK (result_status BETWEEN 100 AND 599),
    resource_kind TEXT,
    resource_id TEXT,
    response_json TEXT CHECK (response_json IS NULL OR json_valid(response_json)),
    created_at TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    PRIMARY KEY (subject_id, operation, idempotency_key)
) STRICT, WITHOUT ROWID;

CREATE TABLE schema_migrations (
    version INTEGER PRIMARY KEY CHECK (version > 0),
    name TEXT NOT NULL CHECK (length(name) > 0),
    checksum TEXT NOT NULL CHECK (length(checksum) = 64),
    applied_at TEXT NOT NULL CHECK (length(applied_at) > 0)
) STRICT;

CREATE TABLE storage_credential_revisions (
    credential_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    storage_credential_id TEXT NOT NULL REFERENCES storage_credentials(storage_credential_id),
    secret_type TEXT NOT NULL CHECK (secret_type IN ('STORAGE_ACCESS_KEY', 'STORAGE_SECRET_KEY')),
    key_id TEXT NOT NULL CHECK (length(key_id) > 0),
    nonce BLOB NOT NULL CHECK (length(nonce) > 0),
    ciphertext BLOB NOT NULL CHECK (length(ciphertext) > 0),
    aad_json TEXT NOT NULL CHECK (json_valid(aad_json)),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'SUPERSEDED', 'REVOKED')),
    created_at TEXT NOT NULL,
    retired_at TEXT,
    PRIMARY KEY (credential_id, revision),
    UNIQUE (storage_credential_id, revision, secret_type)
) STRICT, WITHOUT ROWID;

CREATE TABLE storage_credentials (
    storage_credential_id TEXT PRIMARY KEY,
    owner_subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    display_name TEXT NOT NULL CHECK (length(display_name) > 0),
    provider TEXT NOT NULL CHECK (provider IN ('OSS', 'S3', 'COS', 'OBS')),
    current_revision INTEGER NOT NULL CHECK (current_revision > 0),
    revision INTEGER NOT NULL CHECK (revision > 0),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE subject_grants (
    subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    grant_code TEXT NOT NULL CHECK (grant_code IN (
        'ROLE_BASIC_USER', 'ROLE_OPERATOR', 'ROLE_DATA_SOURCE_ADMIN',
        'ROLE_NODE_ADMIN', 'ROLE_SYSTEM_ADMIN', 'CAP_PRODUCTION_TASK',
        'CAP_EXPERT_CONFIG', 'CAP_SENSITIVE_COMMAND', 'CAP_AUDIT_LOG',
        'CAP_GLOBAL_SCHEDULING_LOG'
    )),
    granted_by TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    granted_at TEXT NOT NULL,
    PRIMARY KEY (subject_id, grant_code)
) STRICT, WITHOUT ROWID;

CREATE TABLE "subject_object_scopes" (
    subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    scope_type TEXT NOT NULL CHECK (scope_type IN (
        'DATA_SOURCE_USE', 'DATA_SOURCE_MANAGE', 'NODE_USE',
        'NODE_OPERATE', 'NODE_MANAGE', 'TASK_OPERATE_BY_DATA_SOURCE',
        'TEMPLATE_USE', 'TEMPLATE_MANAGE'
    )),
    object_id TEXT NOT NULL CHECK (length(object_id) > 0 AND object_id <> '*'),
    granted_by TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    granted_at TEXT NOT NULL,
    PRIMARY KEY (subject_id, scope_type, object_id)
) STRICT, WITHOUT ROWID;

CREATE TABLE subject_permission_versions (
    subject_id TEXT PRIMARY KEY REFERENCES auth_subjects(subject_id),
    revision INTEGER NOT NULL DEFAULT 1 CHECK (revision > 0),
    deployment_owner INTEGER NOT NULL DEFAULT 0 CHECK (deployment_owner IN (0, 1)),
    modified_by TEXT REFERENCES auth_subjects(subject_id),
    modified_at TEXT
, audit_bootstrap_consumed INTEGER NOT NULL DEFAULT 0 CHECK (audit_bootstrap_consumed IN (0, 1))) STRICT, WITHOUT ROWID;

CREATE TABLE sys_credential_revisions (
    credential_id TEXT NOT NULL,
    revision INTEGER NOT NULL CHECK (revision > 0),
    data_source_id TEXT NOT NULL REFERENCES data_sources(data_source_id),
    key_id TEXT NOT NULL CHECK (length(key_id) > 0),
    nonce BLOB NOT NULL CHECK (length(nonce) > 0),
    ciphertext BLOB NOT NULL CHECK (length(ciphertext) > 0),
    aad_json TEXT NOT NULL CHECK (json_valid(aad_json)),
    status TEXT NOT NULL CHECK (status IN ('ACTIVE', 'SUPERSEDED', 'REVOKED')),
    created_at TEXT NOT NULL,
    retired_at TEXT,
    PRIMARY KEY (credential_id, revision)
) STRICT, WITHOUT ROWID;

CREATE TABLE task_display_facts (
    task_id TEXT PRIMARY KEY REFERENCES tasks(task_id),
    data_source_name TEXT CHECK (data_source_name IS NULL OR length(data_source_name) > 0),
    environment TEXT CHECK (environment IS NULL OR environment IN ('DEVELOPMENT', 'TEST', 'STAGING', 'PRODUCTION')),
    node_name TEXT CHECK (node_name IS NULL OR length(node_name) > 0),
    captured_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE task_executions (
    execution_id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL UNIQUE REFERENCES tasks(task_id),
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    agent_id TEXT REFERENCES agents(agent_id),
    state TEXT NOT NULL CHECK (state IN ('STARTING', 'RUNNING', 'CANCELLING', 'SUCCEEDED', 'FAILED', 'CANCELLED')),
    revision INTEGER NOT NULL CHECK (revision > 0),
    reconciliation_required INTEGER NOT NULL DEFAULT 0 CHECK (reconciliation_required IN (0, 1)),
    process_evidence_json TEXT CHECK (process_evidence_json IS NULL OR json_valid(process_evidence_json)),
    result_summary_json TEXT CHECK (result_summary_json IS NULL OR json_valid(result_summary_json)),
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    updated_at TEXT NOT NULL
, cancellation_request_id TEXT, cancellation_requested_at TEXT, cancellation_deadline TEXT, cancellation_reason TEXT CHECK (
    cancellation_reason IS NULL OR cancellation_reason IN ('USER_REQUEST', 'TIMEOUT')
), progress_json TEXT CHECK (progress_json IS NULL OR json_valid(progress_json)), startup_deadline TEXT) STRICT, WITHOUT ROWID;

CREATE TABLE task_waiting_index (
    task_id TEXT PRIMARY KEY REFERENCES tasks(task_id),
    node_id TEXT NOT NULL,
    task_type TEXT NOT NULL,
    submitted_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

CREATE TABLE "tasks" (
    task_id TEXT PRIMARY KEY,
    creator_subject_id TEXT NOT NULL REFERENCES auth_subjects(subject_id),
    data_source_id TEXT NOT NULL,
    node_id TEXT NOT NULL REFERENCES "execution_node_references"(node_id),
    precheck_id TEXT NOT NULL REFERENCES precheck_runs(precheck_id),
    credential_id TEXT NOT NULL,
    credential_revision INTEGER NOT NULL CHECK (credential_revision > 0),
    config_fingerprint TEXT NOT NULL CHECK (length(config_fingerprint) = 64),
    tool_version TEXT NOT NULL,
    metadata_version TEXT NOT NULL,
    capability_version TEXT NOT NULL,
    snapshot_json TEXT NOT NULL CHECK (json_valid(snapshot_json)),
    planned_argv_json TEXT NOT NULL CHECK (json_valid(planned_argv_json)),
    planned_command_redacted TEXT NOT NULL,
    submitted_at TEXT NOT NULL, snapshot_version TEXT NOT NULL DEFAULT 'v1', parent_task_id TEXT DEFAULT NULL REFERENCES tasks(task_id), derived_from_task_id TEXT DEFAULT NULL REFERENCES tasks(task_id), template_id TEXT DEFAULT NULL, storage_credential_id TEXT, storage_credential_revision INTEGER CHECK (storage_credential_revision IS NULL OR storage_credential_revision > 0), derivation_kind TEXT CHECK (
    derivation_kind IS NULL OR derivation_kind IN ('REBUILD_FROM_CONFIG', 'RERUN_FROM_SCRATCH', 'CHECKPOINT_RESUME')
)
, task_type TEXT NOT NULL DEFAULT 'OBDUMPER_EXPORT'
    CHECK (task_type IN ('OBDUMPER_EXPORT', 'OBLOADER_NORMAL_IMPORT', 'OBLOADER_DIRECT_LOAD')), submitted_permission_revision INTEGER CHECK (submitted_permission_revision IS NULL OR submitted_permission_revision > 0), submitted_permission_scope_json TEXT CHECK (submitted_permission_scope_json IS NULL OR json_valid(submitted_permission_scope_json))) STRICT, WITHOUT ROWID;

CREATE INDEX idx_agent_data_source_connection_test_receipts_test
ON agent_data_source_connection_test_receipts(connection_test_id, operation, created_at);

CREATE INDEX idx_agent_data_source_connection_test_secret_resolution_receipts_test
ON agent_data_source_connection_test_secret_resolution_receipts(connection_test_id, created_at);

CREATE INDEX idx_agent_precheck_receipts_precheck ON agent_precheck_receipts(precheck_id, operation, created_at);

CREATE INDEX idx_agent_precheck_secret_resolution_precheck
ON agent_precheck_secret_resolution_receipts(precheck_id, created_at);

CREATE INDEX idx_audit_actor_time ON audit_events(actor_type, actor_id, occurred_at DESC);

CREATE INDEX idx_audit_object_time ON audit_events(object_type, object_id, occurred_at DESC);

CREATE INDEX idx_audit_query_time ON audit_events(
    (substr(occurred_at,1,19)||substr((CASE WHEN substr(occurred_at,20,1)='.' THEN substr(occurred_at,21,length(occurred_at)-21) ELSE '' END)||'000000000',1,9)),
    audit_event_id
);

CREATE INDEX idx_data_source_connection_test_runs_node_status_created
ON data_source_connection_test_runs(node_id, status, created_at);

CREATE INDEX idx_data_source_connection_test_runs_source_created
ON data_source_connection_test_runs(data_source_id, created_at DESC);

CREATE INDEX idx_data_sources_list ON data_sources(state, environment, normalized_name);

CREATE INDEX idx_drafts_kind_owner ON export_drafts(draft_kind, owner_subject_id, updated_at DESC) WHERE deleted_at IS NULL;

CREATE INDEX idx_execution_events_sequence ON execution_events(execution_id, event_seq);

CREATE INDEX idx_execution_leases_expiry ON execution_leases(status, expires_at);

CREATE INDEX idx_execution_nodes_environment_check ON execution_nodes(node_id, environment_check_status);

CREATE INDEX idx_execution_secret_resolution_receipts_execution
    ON execution_secret_resolution_receipts(execution_id, lease_id, lease_epoch);

CREATE INDEX idx_export_drafts_active_owner_updated ON export_drafts(owner_subject_id, updated_at DESC, draft_id DESC) WHERE deleted_at IS NULL;

CREATE INDEX idx_export_drafts_owner_updated ON export_drafts(owner_subject_id, updated_at DESC);

CREATE INDEX idx_log_batches_query_time ON log_batches(
    (substr(received_at,1,19)||substr((CASE WHEN substr(received_at,20,1)='.' THEN substr(received_at,21,length(received_at)-21) ELSE '' END)||'000000000',1,9))
);

CREATE INDEX idx_log_batches_stream_received
    ON log_batches(stream_id, received_at, batch_id);

CREATE INDEX idx_log_segment_cleanup_task ON log_segment_cleanup(task_id, state);

CREATE INDEX idx_log_segments_retention ON log_segments(state, retain_until);

CREATE INDEX idx_log_streams_execution ON log_streams(execution_id, source_kind, stream_epoch);

CREATE INDEX idx_precheck_draft_revision ON precheck_runs(draft_id, draft_revision);

CREATE INDEX idx_precheck_node_status_expiry ON precheck_runs(node_id, status, valid_until);

CREATE INDEX idx_request_idempotency_expiry ON request_idempotency(expires_at);

CREATE UNIQUE INDEX idx_single_permission_deployment_owner ON subject_permission_versions(deployment_owner) WHERE deployment_owner = 1;

CREATE INDEX idx_task_display_facts_environment ON task_display_facts(environment);

CREATE INDEX idx_task_executions_active ON task_executions(state, task_id)
WHERE state IN ('STARTING','RUNNING','CANCELLING');

CREATE INDEX idx_task_executions_finished_time ON task_executions(julianday(finished_at), task_id)
WHERE state IN ('SUCCEEDED','FAILED','CANCELLED') AND finished_at IS NOT NULL;

CREATE INDEX idx_task_executions_node_state ON task_executions(node_id, state);

CREATE INDEX idx_task_executions_reconciling ON task_executions(task_id)
WHERE reconciliation_required = 1;

CREATE INDEX idx_task_waiting_node_type_order ON task_waiting_index(node_id, task_type, submitted_at, task_id);

CREATE INDEX idx_tasks_creator_created ON tasks(creator_subject_id, submitted_at DESC);

CREATE INDEX idx_tasks_data_source_created ON tasks(data_source_id, submitted_at DESC);

CREATE INDEX idx_tasks_derived_from ON tasks(derived_from_task_id) WHERE derived_from_task_id IS NOT NULL;

CREATE INDEX idx_tasks_parent_task ON tasks(parent_task_id) WHERE parent_task_id IS NOT NULL;

CREATE INDEX idx_tasks_precheck ON tasks(precheck_id);

CREATE INDEX idx_tasks_read_scope ON tasks(creator_subject_id, data_source_id);

CREATE INDEX idx_tasks_submitted_order ON tasks(submitted_at DESC, task_id DESC);

CREATE INDEX idx_tasks_template ON tasks(template_id) WHERE template_id IS NOT NULL;

CREATE INDEX idx_templates_capability ON export_config_templates(capability_version);

CREATE INDEX idx_templates_owner ON export_config_templates(owner_subject_id);

CREATE INDEX idx_templates_owner_type ON export_config_templates(owner_subject_id, task_type);

CREATE UNIQUE INDEX uq_agents_active_node ON agents(node_id) WHERE status = 'ACTIVE';

CREATE TRIGGER audit_events_no_delete
BEFORE DELETE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE TRIGGER audit_events_no_update
BEFORE UPDATE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit events are append-only');
END;

CREATE TRIGGER audit_query_position_after_insert
AFTER INSERT ON audit_events
BEGIN
    INSERT INTO audit_query_positions(audit_event_id) VALUES(NEW.audit_event_id);
END;

CREATE TRIGGER config_templates_type_immutable
BEFORE UPDATE OF task_type ON export_config_templates
WHEN NEW.task_type <> OLD.task_type
BEGIN
    SELECT RAISE(ABORT, 'template type is immutable');
END;

CREATE TRIGGER execution_claim_receipts_no_delete BEFORE DELETE ON execution_claim_receipts BEGIN SELECT RAISE(ABORT, 'execution claim receipt is immutable'); END;

CREATE TRIGGER execution_claim_receipts_no_update BEFORE UPDATE ON execution_claim_receipts BEGIN SELECT RAISE(ABORT, 'execution claim receipt is immutable'); END;

CREATE TRIGGER execution_events_no_delete
BEFORE DELETE ON execution_events
BEGIN
    SELECT RAISE(ABORT, 'execution events are append-only');
END;

CREATE TRIGGER execution_events_no_update
BEFORE UPDATE ON execution_events
BEGIN
    SELECT RAISE(ABORT, 'execution events are append-only');
END;

CREATE TRIGGER execution_node_references_no_delete BEFORE DELETE ON execution_node_references
BEGIN SELECT RAISE(ABORT, 'execution node reference is immutable'); END;

CREATE TRIGGER execution_node_references_no_update BEFORE UPDATE ON execution_node_references
BEGIN SELECT RAISE(ABORT, 'execution node reference is immutable'); END;

CREATE TRIGGER execution_nodes_create_identity AFTER INSERT ON execution_nodes
BEGIN INSERT INTO execution_node_references(node_id) VALUES (NEW.node_id); END;

CREATE TRIGGER execution_nodes_identity_no_update BEFORE UPDATE OF node_id ON execution_nodes
WHEN NEW.node_id != OLD.node_id
BEGIN SELECT RAISE(ABORT, 'execution node identity is immutable'); END;

CREATE TRIGGER execution_nodes_no_reused_identity BEFORE INSERT ON execution_nodes
WHEN EXISTS (SELECT 1 FROM execution_node_references WHERE node_id = NEW.node_id)
BEGIN SELECT RAISE(ABORT, 'execution node identity cannot be reused'); END;

CREATE TRIGGER execution_resource_allocations_no_delete BEFORE DELETE ON execution_resource_allocations BEGIN SELECT RAISE(ABORT, 'execution resource allocation is immutable'); END;

CREATE TRIGGER execution_resource_allocations_no_update BEFORE UPDATE ON execution_resource_allocations BEGIN SELECT RAISE(ABORT, 'execution resource allocation is immutable'); END;

CREATE TRIGGER initial_audit_access_no_delete
BEFORE DELETE ON subject_permission_versions
WHEN OLD.audit_bootstrap_consumed = 1
BEGIN SELECT RAISE(ABORT, 'initial audit access evidence is immutable'); END;

CREATE TRIGGER initial_audit_access_no_reset
BEFORE UPDATE OF audit_bootstrap_consumed ON subject_permission_versions
WHEN OLD.audit_bootstrap_consumed = 1 AND NEW.audit_bootstrap_consumed <> 1
BEGIN SELECT RAISE(ABORT, 'initial audit access evidence is immutable'); END;

CREATE TRIGGER log_segment_cleanup_immutable
BEFORE UPDATE ON log_segment_cleanup
WHEN OLD.state <> 'DELETING' OR NEW.state <> 'DELETED'
 OR NEW.segment_id <> OLD.segment_id OR NEW.task_id <> OLD.task_id
 OR NEW.storage_key <> OLD.storage_key OR NEW.segment_state <> OLD.segment_state
 OR NEW.byte_length <> OLD.byte_length OR NEW.content_digest IS NOT OLD.content_digest
 OR NEW.marked_at <> OLD.marked_at
BEGIN
    SELECT RAISE(ABORT, 'log cleanup evidence is immutable');
END;

CREATE TRIGGER log_segment_cleanup_no_delete
BEFORE DELETE ON log_segment_cleanup
BEGIN
    SELECT RAISE(ABORT, 'log cleanup evidence is immutable');
END;

CREATE TRIGGER schema_migrations_no_delete
BEFORE DELETE ON schema_migrations
BEGIN
    SELECT RAISE(ABORT, 'migration history is immutable');
END;

CREATE TRIGGER schema_migrations_no_update
BEFORE UPDATE ON schema_migrations
BEGIN
    SELECT RAISE(ABORT, 'migration history is immutable');
END;

CREATE TRIGGER sealed_log_segments_no_delete
BEFORE DELETE ON log_segments
WHEN OLD.state = 'SEALED' AND NOT EXISTS (
    SELECT 1 FROM log_segment_cleanup c
    WHERE c.segment_id = OLD.segment_id AND c.state = 'DELETING'
      AND c.storage_key = OLD.storage_key AND c.byte_length = OLD.byte_length
      AND c.content_digest IS OLD.content_digest
)
BEGIN
    SELECT RAISE(ABORT, 'sealed log segments require retention cleanup');
END;

CREATE TRIGGER sealed_log_segments_no_update
BEFORE UPDATE ON log_segments
WHEN OLD.state = 'SEALED'
BEGIN
    SELECT RAISE(ABORT, 'sealed log segments are immutable');
END;

CREATE TRIGGER task_display_facts_no_delete
BEFORE DELETE ON task_display_facts
BEGIN
    SELECT RAISE(ABORT, 'task display facts are immutable');
END;

CREATE TRIGGER task_display_facts_no_update
BEFORE UPDATE ON task_display_facts
BEGIN
    SELECT RAISE(ABORT, 'task display facts are immutable');
END;

CREATE TRIGGER task_execution_startup_deadline_immutable
BEFORE UPDATE OF startup_deadline ON task_executions
WHEN NEW.startup_deadline IS NOT OLD.startup_deadline
BEGIN
    SELECT RAISE(ABORT, 'execution startup deadline is immutable');
END;

CREATE TRIGGER task_waiting_after_execution AFTER INSERT ON task_executions BEGIN
    DELETE FROM task_waiting_index WHERE task_id = NEW.task_id;
END;

CREATE TRIGGER task_waiting_after_execution_delete AFTER DELETE ON task_executions BEGIN
    INSERT INTO task_waiting_index
    SELECT task_id, node_id, task_type, submitted_at FROM tasks WHERE task_id = OLD.task_id;
END;

CREATE TRIGGER task_waiting_after_execution_rebind AFTER UPDATE OF task_id ON task_executions
WHEN OLD.task_id != NEW.task_id BEGIN
    DELETE FROM task_waiting_index WHERE task_id = NEW.task_id;
    INSERT INTO task_waiting_index
    SELECT task_id, node_id, task_type, submitted_at FROM tasks WHERE task_id = OLD.task_id;
END;

CREATE TRIGGER task_waiting_after_submit AFTER INSERT ON tasks BEGIN
    INSERT INTO task_waiting_index VALUES(NEW.task_id, NEW.node_id, NEW.task_type, NEW.submitted_at);
END;

CREATE TRIGGER tasks_no_delete
BEFORE DELETE ON tasks
BEGIN
    SELECT RAISE(ABORT, 'tasks are immutable');
END;

CREATE TRIGGER tasks_no_update
BEFORE UPDATE ON tasks
BEGIN
    SELECT RAISE(ABORT, 'tasks are immutable');
END;

INSERT INTO ordinary_log_retention_policy(policy_id,revision) VALUES ('ordinary-task-logs',1);
INSERT INTO platform_scheduling_policy(policy_id,revision) VALUES ('platform-executions',1);
INSERT INTO platform_scheduling_timing_policy(policy_id,revision) VALUES ('execution-timing',1);
INSERT INTO platform_scheduling_candidate_policy(policy_id,candidate_order,revision) VALUES ('candidate-order','EXISTING',1);
