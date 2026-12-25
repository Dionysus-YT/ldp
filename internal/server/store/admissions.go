package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"ldp/internal/agentprotocol"
	"ldp/internal/identifier"
	"regexp"
	"time"
)

type Admission struct {
	ID       string `json:"id"`
	Hostname string `json:"hostname"`
	Platform string `json:"platform"`
	SourceIP string `json:"sourceIp"`
	Code     string `json:"code"`
}
type AdmissionRequest struct {
	AgentID, Hostname, Platform, SourceIP, ProtocolVersion string
	Digest                                                 []byte
	Now                                                    time.Time
}

var hostPattern = regexp.MustCompile(`^[a-zA-Z0-9\p{L}\p{N}_.-]{1,200}$`)
var ErrAdmissionFull = errors.New("agent admission queue is full")

// ApplyAdmission 仅登记摘要；重试不能改写申请的身份或平台，也不能恢复已撤销的绑定。
func (s *Store) ApplyAdmission(ctx context.Context, in AdmissionRequest) (AgentEnrollmentResult, error) {
	var out AgentEnrollmentResult
	if !identifier.IsCanonicalUUIDV4(in.AgentID) || len(in.Digest) != 32 || !hostPattern.MatchString(in.Hostname) || in.ProtocolVersion != agentprotocol.Version || (in.Platform != "WINDOWS_AMD64" && in.Platform != "LINUX_AMD64" && in.Platform != "LINUX_ARM64") {
		return out, ErrEnrollmentRejected
	}
	err := s.withWrite(ctx, func(tx *sql.Tx) error {
		var digest []byte
		var status, platform, host, node, ip string
		var seen int64
		now := in.Now.Unix()
		err := tx.QueryRowContext(ctx, `SELECT credential_digest,status,platform,hostname,coalesce(node_id,''),last_seen,source_ip FROM agent_admissions WHERE agent_id=?`, in.AgentID).Scan(&digest, &status, &platform, &host, &node, &seen, &ip)
		if errors.Is(err, sql.ErrNoRows) {
			var exists bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agents WHERE agent_id=? OR credential_digest=?) OR EXISTS(SELECT 1 FROM agent_admissions WHERE credential_digest=?)`, in.AgentID, in.Digest, in.Digest).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return ErrEnrollmentRejected
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM agent_admissions WHERE status='PENDING' AND last_seen<?`, now-600); err != nil {
				return err
			}
			id, err := identifier.NewUUIDV4()
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `INSERT INTO agent_admissions(admission_id,agent_id,credential_digest,hostname,platform,source_ip,protocol_version,status,last_seen) SELECT ?,?,?,?,?,?,?,'PENDING',? WHERE (SELECT count(*) FROM agent_admissions WHERE status='PENDING')<256`, id, in.AgentID, in.Digest, in.Hostname, in.Platform, in.SourceIP, in.ProtocolVersion, now)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return ErrAdmissionFull
			}
			return nil
		}
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(in.Digest, digest) != 1 || in.Platform != platform || host != in.Hostname {
			return ErrEnrollmentRejected
		}
		switch status {
		case "PENDING":
			if now-seen >= 15 || ip != in.SourceIP {
				_, err = tx.ExecContext(ctx, `UPDATE agent_admissions SET last_seen=?,source_ip=? WHERE agent_id=?`, now, in.SourceIP, in.AgentID)
			}
			return err
		case "APPROVED":
			identity, err := authenticateAgentDigest(ctx, tx, in.Digest)
			if err != nil || identity.AgentID != in.AgentID || identity.NodeID != node {
				return ErrEnrollmentRejected
			}
			out.AgentID = in.AgentID
			out.NodeID = node
			out.Replayed = true
			var empty bool
			if err := tx.QueryRowContext(ctx, `SELECT tool_home='' AND java_path='' AND allowed_roots_json='[]' FROM execution_nodes WHERE node_id=? AND management_state!='ARCHIVED'`, node).Scan(&empty); err != nil {
				return err
			}
			if empty {
				return nil
			}
			out.RuntimeConfiguration, err = loadAgentEnrollmentRuntimeConfiguration(ctx, tx, node)
			return err
		default:
			return ErrEnrollmentRejected
		}
	})
	return out, err
}
func (s *Store) PendingAdmissions(ctx context.Context, now time.Time) ([]Admission, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT admission_id,hostname,platform,source_ip,credential_digest FROM agent_admissions WHERE status='PENDING' AND last_seen>=? ORDER BY hostname,admission_id`, now.Unix()-60)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []Admission{}
	for rows.Next() {
		var a Admission
		var digest []byte
		if err := rows.Scan(&a.ID, &a.Hostname, &a.Platform, &a.SourceIP, &digest); err != nil {
			return nil, err
		}
		a.Code = fmt.Sprintf("%X", digest[:5])
		items = append(items, a)
	}
	return items, rows.Err()
}
func (s *Store) RejectAdmission(ctx context.Context, id, actor, request string, now time.Time) error {
	return s.withWrite(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE agent_admissions SET status='REJECTED' WHERE admission_id=? AND status='PENDING' AND EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, id, actor)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrEnrollmentRejected
		}
		return insertAudit(ctx, tx, "SUBJECT", actor, "AGENT_ADMISSION_REJECTED", "AGENT_ADMISSION", id, "SUCCEEDED", request, now)
	})
}
func approveAdmission(ctx context.Context, tx *sql.Tx, in ExecutionNodeCreate) error {
	res, err := tx.ExecContext(ctx, `UPDATE agent_admissions SET status='APPROVED',node_id=? WHERE admission_id=? AND status='PENDING' AND platform=? AND last_seen>=? AND EXISTS(SELECT 1 FROM auth_subjects WHERE subject_id=? AND account_status='ACTIVE')`, in.NodeID, in.AdmissionID, in.Platform, in.CreatedAt.Unix()-60, in.CreatorSubjectID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrEnrollmentRejected
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO agents(agent_id,node_id,credential_digest,credential_revision,status,protocol_version,capacity_total,capacity_used,facts_revision,created_at,environment_inspection_authorized) SELECT agent_id,node_id,credential_digest,1,'ACTIVE',protocol_version,1,0,0,?,1 FROM agent_admissions WHERE admission_id=?`, utcText(in.CreatedAt), in.AdmissionID)
	if err != nil {
		return err
	}
	return insertAudit(ctx, tx, "SUBJECT", in.CreatorSubjectID, "AGENT_ADMISSION_APPROVED", "AGENT_ADMISSION", in.AdmissionID, "SUCCEEDED", in.RequestID, in.CreatedAt)
}
