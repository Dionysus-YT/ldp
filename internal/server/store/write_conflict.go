package store

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"strings"

	"ldp/internal/directload"
	"ldp/internal/importdomain"
	"ldp/internal/outputpath"
)

// 仅从冻结计划提取逻辑范围。不能把控制面所在主机的路径规则应用于其他节点。
type writeTarget struct {
	unknown                   bool
	source, database          string
	tables                    map[string]struct{}
	node, platform, directory string
	endpoint, bucket          string
}

func plannedWriteTarget(kind, source, node, platform, snapshot, argv string) (writeTarget, error) {
	invalid := errors.New("invalid frozen write target")
	switch kind {
	case directload.TaskType:
		var d DirectLoadSnapshot
		if json.Unmarshal([]byte(snapshot), &d) != nil || d.Config.Database == "" || d.Config.Table == "" {
			return writeTarget{}, invalid
		}
		return writeTarget{source: source, database: d.Config.Database, tables: map[string]struct{}{strings.ToUpper(d.Config.Table): {}}}, nil
	case importdomain.TaskType:
		var n NormalImportSnapshot
		if json.Unmarshal([]byte(snapshot), &n) != nil || n.Config.Database == "" {
			return writeTarget{}, invalid
		}
		target := writeTarget{source: source, database: n.Config.Database}
		// 当前普通导入仅映射列，清单的 Object 是实际写入对象。整库和未知范围保护整个库。
		if n.Config.Scope != "SPECIFIC" || len(n.InputManifest.Files) == 0 || len(n.InputManifest.Files) != n.InputManifest.FileCount {
			return target, nil
		}
		tables := make(map[string]struct{})
		for _, f := range n.InputManifest.Files {
			if f.Object == "" {
				return target, nil
			}
			tables[strings.ToUpper(f.Object)] = struct{}{}
		}
		target.tables = tables
		return target, nil
	case "OBDUMPER_EXPORT":
		var args []string
		if json.Unmarshal([]byte(argv), &args) != nil {
			return writeTarget{}, invalid
		}
		for i, arg := range args {
			if arg != "--file-path" || i+1 == len(args) {
				continue
			}
			raw := args[i+1]
			if outputpath.IsExportOutputPath(platform, raw) {
				if platform != outputpath.PlatformWindowsAMD64 {
					raw = path.Clean(raw)
				}
				return writeTarget{node: node, platform: platform, directory: raw}, nil
			}
			u, err := url.Parse(raw)
			if err != nil || u.Host == "" || u.User != nil || u.Path == "" {
				return writeTarget{}, invalid
			}
			if scheme, ok := storageURIScheme(strings.ToUpper(u.Scheme)); !ok || scheme != u.Scheme {
				return writeTarget{}, invalid
			}
			// 仅 region 或端点不可确定时，不能据此推断相同 Bucket 下的两个范围互不重叠。
			endpoint := strings.TrimRight(strings.ToLower(u.Query().Get("endpoint")), "/")
			endpoint = strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
			return writeTarget{endpoint: endpoint, bucket: strings.ToLower(u.Host), directory: path.Clean(u.Path)}, nil
		}
	}
	return writeTarget{}, invalid
}

func (a writeTarget) overlaps(b writeTarget) bool {
	// 历史活动记录缺少可识别范围时，保守保护同一数据源或可能共享的输出，不能使整个列表不可读取。
	if a.unknown {
		return a.source != "" && a.source == b.source || a.node != "" && (b.bucket != "" || a.node == b.node)
	}
	if b.unknown {
		return b.overlaps(a)
	}
	if a.database != "" || b.database != "" {
		if a.source != b.source || !strings.EqualFold(a.database, b.database) {
			return false
		}
		if len(a.tables) == 0 || len(b.tables) == 0 {
			return true
		}
		for name := range a.tables {
			if _, ok := b.tables[name]; ok {
				return true
			}
		}
		return false
	}
	if a.bucket != "" || b.bucket != "" {
		if a.bucket != b.bucket || (a.endpoint != "" && b.endpoint != "" && a.endpoint != b.endpoint) {
			return false
		}
		return strings.HasPrefix(a.directory, b.directory) || strings.HasPrefix(b.directory, a.directory)
	}
	return a.node == b.node && (outputpath.WithinAllowedRoot(a.platform, a.directory, b.directory) || outputpath.WithinAllowedRoot(a.platform, b.directory, a.directory))
}

const writeTargetColumns = "t.task_type,t.data_source_id,t.node_id,n.platform,t.snapshot_json,t.planned_argv_json"

func heldWriteTargets(ctx context.Context, q sqlQueryReader) ([]writeTarget, error) {
	// 超时释放的是平台额度。写入保护只由已确认的停止事实解除，包括恢复核对取得的证据。
	rows, err := q.QueryContext(ctx, `SELECT `+writeTargetColumns+`
 FROM task_executions e JOIN planned_tasks t ON t.task_id=e.task_id JOIN execution_nodes n ON n.node_id=t.node_id
 WHERE (e.state IN ('STARTING','RUNNING','CANCELLING','TIMED_OUT') OR e.reconciliation_required=1
   OR EXISTS (SELECT 1 FROM execution_resource_allocations a WHERE a.execution_id=e.execution_id))
 AND `+budgetStillHeld+`
 AND NOT EXISTS (SELECT 1 FROM execution_recoveries rec WHERE rec.execution_id=e.execution_id AND rec.stopped_at IS NOT NULL)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var targets []writeTarget
	for rows.Next() {
		var kind, source, node, platform, snapshot, argv string
		if err := rows.Scan(&kind, &source, &node, &platform, &snapshot, &argv); err != nil {
			return nil, err
		}
		target, err := plannedWriteTarget(kind, source, node, platform, snapshot, argv)
		if err != nil {
			target = writeTarget{unknown: true, source: source}
			if kind == "OBDUMPER_EXPORT" {
				target = writeTarget{unknown: true, node: node}
			}
		}
		targets = append(targets, target)
	}
	return targets, rows.Err()
}

func conflictsWithHeld(held []writeTarget, kind, source, node, platform, snapshot, argv string) (bool, error) {
	target, err := plannedWriteTarget(kind, source, node, platform, snapshot, argv)
	if err != nil {
		return false, err
	}
	for _, other := range held {
		if target.overlaps(other) {
			return true, nil
		}
	}
	return false, nil
}

// 等待原因仅向调用者返回是否冲突，不披露冲突任务、凭据或目录。
func writeConflict(ctx context.Context, q sqlQueryReader, taskID string) (bool, error) {
	held, err := heldWriteTargets(ctx, q)
	if err != nil || len(held) == 0 {
		return false, err
	}
	var kind, source, node, platform, snapshot, argv string
	if err := q.QueryRowContext(ctx, `SELECT `+writeTargetColumns+` FROM planned_tasks t JOIN execution_nodes n ON n.node_id=t.node_id WHERE t.task_id=?`, taskID).Scan(&kind, &source, &node, &platform, &snapshot, &argv); err != nil {
		return false, err
	}
	return conflictsWithHeld(held, kind, source, node, platform, snapshot, argv)
}
