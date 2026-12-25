DROP TABLE agent_enrollment_tokens;
CREATE TABLE agent_admissions (
    admission_id TEXT PRIMARY KEY,
    agent_id TEXT NOT NULL UNIQUE,
    credential_digest BLOB NOT NULL UNIQUE CHECK(length(credential_digest)=32),
    hostname TEXT NOT NULL,
    platform TEXT NOT NULL CHECK(platform IN ('WINDOWS_AMD64','LINUX_AMD64','LINUX_ARM64')),
    source_ip TEXT NOT NULL,
    protocol_version TEXT NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('PENDING','APPROVED','REJECTED','REVOKED')),
    node_id TEXT UNIQUE REFERENCES execution_node_references(node_id),
    last_seen INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX agent_admissions_pending ON agent_admissions(status,last_seen);
