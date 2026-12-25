package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// taskListMaxFilterValues 限制多选筛选值数量，避免查询退化为任意枚举。
const taskListMaxFilterValues = 8

// taskListFilterOptionLimit 是每个筛选维度返回的候选上限。
const taskListFilterOptionLimit = 100

// taskListStateExpression 与详情投影一致：尚无执行记录的已提交任务视为等待调度。
const taskListStateExpression = `COALESCE(e.state, 'WAITING_SCHEDULE')`

const taskListExecutionJoin = ` LEFT JOIN task_executions e ON e.task_id = t.task_id`
const taskListDisplayJoins = ` LEFT JOIN task_display_facts f ON f.task_id = t.task_id
	LEFT JOIN auth_subjects creator ON creator.subject_id = t.creator_subject_id`
const taskListFrom = ` FROM tasks t` + taskListExecutionJoin + taskListDisplayJoins
const activeTaskExecution = `e.state IN ('STARTING','RUNNING','CANCELLING')`
const finishedTaskExecution = `e.state IN ('SUCCEEDED','FAILED','CANCELLED','TIMED_OUT') AND e.finished_at IS NOT NULL`

// buildTaskListPredicate 生成授权范围与筛选条件。授权谓词始终位于最前且不可被筛选覆盖；
// 所有用户输入只作为绑定参数，不拼接进 SQL 文本。
func buildTaskListPredicate(input TaskListQuery) (string, []any, error) {
	if strings.TrimSpace(input.SubjectID) == "" {
		return "", nil, errors.New("task list subject is invalid")
	}
	if len(input.Types) > taskListMaxFilterValues || len(input.States) > taskListMaxFilterValues || len(input.Keyword) > 256 {
		return "", nil, errors.New("task list filter is invalid")
	}
	clauses := []string{
		`EXISTS (SELECT 1 FROM auth_subjects subject WHERE subject.subject_id = ? AND subject.account_status = 'ACTIVE')`,
		`((? = 1 AND ` + managedGlobalTaskRead() + `) OR (t.creator_subject_id = ? AND ` + managedTaskOwnerRead("t") + `) OR EXISTS (SELECT 1 FROM subject_object_scopes task_scope
            WHERE task_scope.subject_id = ? AND task_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND ` + managedTaskOperatorRead("task_scope") + ` AND task_scope.object_id = t.data_source_id))`,
	}
	args := []any{input.SubjectID, input.GlobalRead, input.SubjectID, input.SubjectID, input.SubjectID}
	add := func(clause string, values ...any) {
		clauses = append(clauses, clause)
		args = append(args, values...)
	}
	if input.TaskID != "" {
		add(`t.task_id = ?`, input.TaskID)
	}
	if input.ParentTaskID != "" {
		add(`t.parent_task_id = ?`, input.ParentTaskID)
	}
	if input.NodeID != "" {
		add(`t.node_id = ?`, input.NodeID)
	}
	if input.OwnedOnly {
		add(`t.creator_subject_id = ?`, input.SubjectID)
	}
	if input.CreatorID != "" {
		add(`t.creator_subject_id = ?`, input.CreatorID)
	}
	if input.DataSourceID != "" {
		add(`t.data_source_id = ?`, input.DataSourceID)
	}
	if input.Environment != "" {
		add(`f.environment = ?`, input.Environment)
	}
	if len(input.Types) > 0 {
		// 类型只收窄授权范围，不能把普通导入投影成导出或忽略筛选。
		values := make([]any, 0, len(input.Types))
		for _, value := range input.Types {
			values = append(values, value)
		}
		add(`t.task_type IN (`+placeholders(len(values))+`)`, values...)
	}
	if len(input.States) > 0 {
		values := make([]any, 0, len(input.States))
		for _, value := range input.States {
			values = append(values, value)
		}
		add(taskListStateExpression+` IN (`+placeholders(len(values))+`)`, values...)
	}
	if keyword := strings.TrimSpace(input.Keyword); keyword != "" {
		pattern := "%" + escapeLikePattern(keyword) + "%"
		add(`(t.task_id LIKE ? ESCAPE '\' OR COALESCE(json_extract(t.snapshot_json, '$.database'), '') LIKE ? ESCAPE '\'
            OR COALESCE(json_extract(t.snapshot_json, '$.config.table'),json_extract(t.snapshot_json, '$.table'), '') LIKE ? ESCAPE '\')`, pattern, pattern, pattern)
	}
	// 时间筛选使用 julianday 比较，避免 RFC 3339 小数秒省略导致的字典序偏差。
	if !input.CreatedFrom.IsZero() {
		add(`julianday(t.submitted_at) >= julianday(?)`, utcText(input.CreatedFrom))
	}
	if !input.CreatedTo.IsZero() {
		add(`julianday(t.submitted_at) < julianday(?)`, utcText(input.CreatedTo))
	}
	if !input.StartedFrom.IsZero() {
		add(`e.started_at IS NOT NULL AND julianday(e.started_at) >= julianday(?)`, utcText(input.StartedFrom))
	}
	if !input.StartedTo.IsZero() {
		add(`e.started_at IS NOT NULL AND julianday(e.started_at) < julianday(?)`, utcText(input.StartedTo))
	}
	if !input.FinishedFrom.IsZero() {
		add(finishedTaskExecution+` AND julianday(e.finished_at) >= julianday(?)`, utcText(input.FinishedFrom))
	}
	if !input.FinishedTo.IsZero() {
		add(finishedTaskExecution+` AND julianday(e.finished_at) < julianday(?)`, utcText(input.FinishedTo))
	}
	return strings.Join(clauses, "\n          AND "), args, nil
}

// 筛选和计数只连接所需事实。首页本人清单从等待、活动和近期终态索引取得候选。
func taskListFilterFrom(input TaskListQuery, overviewOrder bool) (string, []any) {
	from := ` FROM tasks t`
	var args []any
	switch {
	case !input.overviewRecentFrom.IsZero():
		from = ` FROM (
			SELECT task_id FROM task_waiting_index
			UNION ALL SELECT e.task_id FROM task_executions e WHERE ` + activeTaskExecution + `
			UNION ALL SELECT e.task_id FROM task_executions e WHERE ` + finishedTaskExecution + ` AND julianday(e.finished_at) >= julianday(?)
		) recent CROSS JOIN tasks t ON t.task_id = recent.task_id` + taskListExecutionJoin
		args = append(args, utcText(input.overviewRecentFrom))
	case !input.FinishedFrom.IsZero() || !input.FinishedTo.IsZero():
		from = ` FROM task_executions e CROSS JOIN tasks t ON t.task_id = e.task_id`
	case overviewOrder || len(input.States) > 0 || !input.StartedFrom.IsZero() || !input.StartedTo.IsZero():
		from += taskListExecutionJoin
	}
	if input.Environment != "" {
		from += ` LEFT JOIN task_display_facts f ON f.task_id = t.task_id`
	}
	return from, args
}

func placeholders(count int) string {
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

// escapeLikePattern 转义 LIKE 通配符，关键字只按字面匹配。
func escapeLikePattern(value string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
}

// CountFilteredTaskSummaries 与列表使用相同授权及筛选，保证分页数字不会泄露筛选外的任务。
func (s *Store) CountFilteredTaskSummaries(ctx context.Context, input TaskListQuery) (int, error) {
	if s == nil || s.db == nil {
		return 0, errors.New("SQLite store is nil")
	}
	predicate, args, err := buildTaskListPredicate(input)
	if err != nil {
		return 0, err
	}
	from, fromArgs := taskListFilterFrom(input, false)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) `+from+` WHERE `+predicate, append(fromArgs, args...)...).Scan(&total); err != nil {
		return 0, fmt.Errorf("count filtered tasks: %w", err)
	}
	return total, nil
}

// ListTaskSummaries 在 SQLite 查询中裁剪授权范围，并按提交时间和任务 ID 倒序返回。
// 返回值最多为 Limit+1 条，供 HTTP 层生成主体与筛选绑定的下一页游标。
func (s *Store) ListTaskSummaries(ctx context.Context, input TaskListQuery) ([]TaskListItem, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("SQLite store is nil")
	}
	return listTaskSummaries(ctx, s.db, input, false)
}

// listTaskSummaries 允许首页复用同一读取事务及安全投影；排序模式由内部调用固定选择。
func listTaskSummaries(ctx context.Context, reader sqlQueryReader, input TaskListQuery, overviewOrder bool) ([]TaskListItem, error) {
	if input.Limit < 1 || input.Limit > 100 || (input.BeforeSubmitted.IsZero() != (strings.TrimSpace(input.BeforeTaskID) == "")) {
		return nil, errors.New("task list query is invalid")
	}
	predicate, args, err := buildTaskListPredicate(input)
	if err != nil {
		return nil, err
	}
	if !input.BeforeSubmitted.IsZero() {
		before := utcText(input.BeforeSubmitted)
		predicate += "\n          AND (t.submitted_at < ? OR (t.submitted_at = ? AND t.task_id < ?))"
		args = append(args, before, before, input.BeforeTaskID)
	}
	// 可写资格独立于读取范围：全局只读管理员不能借列表获得写操作入口。
	selectArgs := []any{input.SubjectID, input.SubjectID}
	order := "t.submitted_at DESC, t.task_id DESC"
	if overviewOrder {
		order = `CASE ` + taskListStateExpression + ` WHEN 'FAILED' THEN 0 WHEN 'RUNNING' THEN 1 WHEN 'STARTING' THEN 1 WHEN 'CANCELLING' THEN 1 WHEN 'WAITING_SCHEDULE' THEN 2 ELSE 3 END, COALESCE(e.updated_at,t.submitted_at) DESC, t.task_id DESC`
		if !input.OwnedOnly {
			order = `e.finished_at DESC, t.task_id DESC`
		}
	}
	from, fromArgs := taskListFilterFrom(input, overviewOrder)
	pageArgs := append(append(fromArgs, args...), input.Limit+1)
	// 先固定页内标识，再解析快照、展示名称和操作资格，避免为被分页舍弃的记录生成投影。
	rows, err := reader.QueryContext(ctx, `
		WITH task_page AS MATERIALIZED (
			SELECT t.task_id `+from+` WHERE `+predicate+` ORDER BY `+order+` LIMIT ?
		)
        SELECT t.task_id, t.creator_subject_id, t.data_source_id, t.node_id, t.task_type,
               COALESCE(json_extract(t.snapshot_json, '$.config.database'),json_extract(t.snapshot_json, '$.database'), ''),
               COALESCE(json_extract(t.snapshot_json, '$.config.table'),json_extract(t.snapshot_json, '$.table'), ''),
               COALESCE(json_extract(t.snapshot_json, '$.config.scope'),json_extract(t.snapshot_json, '$.scopeKind'), ''),
               t.snapshot_version,
               `+taskListStateExpression+`, COALESCE(e.reconciliation_required, 0),
               t.submitted_at, COALESCE(e.started_at, ''), COALESCE(e.finished_at, ''),
               COALESCE(e.updated_at, t.submitted_at),
               f.data_source_name, f.environment, f.node_name, creator.display_name,
               CASE WHEN e.cancellation_requested_at IS NOT NULL THEN 1 ELSE 0 END,
               CASE WHEN json_extract(e.result_summary_json, '$.checkpointPresent') = 1 THEN 1 ELSE 0 END,
               COALESCE(t.derivation_kind, ''),
               CASE WHEN EXISTS (SELECT 1 FROM data_sources current_ds WHERE current_ds.data_source_id = t.data_source_id) THEN 0 ELSE 1 END,
               CASE WHEN EXISTS (SELECT 1 FROM execution_nodes current_node WHERE current_node.node_id = t.node_id) THEN 0 ELSE 1 END,
               CASE WHEN (t.creator_subject_id = ? AND `+managedTaskOwnerRead("t")+`) OR EXISTS (SELECT 1 FROM subject_object_scopes op_scope
                   WHERE op_scope.subject_id = ? AND op_scope.scope_type = 'TASK_OPERATE_BY_DATA_SOURCE' AND `+managedTaskOperatorRead("op_scope")+` AND op_scope.object_id = t.data_source_id)
                   THEN 1 ELSE 0 END, COALESCE(e.progress_json,'')
		FROM task_page CROSS JOIN tasks t ON t.task_id = task_page.task_id
		`+taskListExecutionJoin+taskListDisplayJoins+`
		ORDER BY `+order, append(pageArgs, selectArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("list authorized tasks: %w", err)
	}
	defer rows.Close()
	items := make([]TaskListItem, 0, input.Limit+1)
	for rows.Next() {
		var item TaskListItem
		var reconciliation, cancellation, checkpoint, sourceDeleted, nodeDeleted, operable int
		var submittedAt, startedAt, finishedAt, updatedAt string
		var dataSourceName, environment, nodeName, creatorName sql.NullString
		var progressJSON string
		if err := rows.Scan(&item.TaskID, &item.CreatorSubjectID, &item.DataSourceID, &item.NodeID,
			&item.TaskType, &item.Database, &item.Table, &item.ScopeKind, &item.SnapshotVersion,
			&item.State, &reconciliation, &submittedAt, &startedAt, &finishedAt, &updatedAt,
			&dataSourceName, &environment, &nodeName, &creatorName,
			&cancellation, &checkpoint, &item.DerivationKind, &sourceDeleted, &nodeDeleted, &operable, &progressJSON); err != nil {
			return nil, fmt.Errorf("scan authorized task: %w", err)
		}
		item.ReconciliationRequired = reconciliation == 1
		item.Progress = projectTaskProgress(progressJSON, item.TaskType, item.ReconciliationRequired)
		item.CancellationRequested = cancellation == 1
		item.CheckpointPresent = checkpoint == 1
		item.Operable = operable == 1
		item.DataSourceDeleted, item.NodeDeleted = sourceDeleted == 1, nodeDeleted == 1
		item.DataSourceName, item.Environment, item.NodeName, item.CreatorName = dataSourceName.String, environment.String, nodeName.String, creatorName.String
		if item.SubmittedAt, err = parseTaskListTime(submittedAt, true); err != nil {
			return nil, fmt.Errorf("parse task submitted time: %w", err)
		}
		if item.StartedAt, err = parseTaskListTime(startedAt, false); err != nil {
			return nil, fmt.Errorf("parse task started time: %w", err)
		}
		if item.FinishedAt, err = parseTaskListTime(finishedAt, false); err != nil {
			return nil, fmt.Errorf("parse task finished time: %w", err)
		}
		if item.UpdatedAt, err = parseTaskListTime(updatedAt, true); err != nil {
			return nil, fmt.Errorf("parse task updated time: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate authorized tasks: %w", err)
	}
	if err := projectWaitingReasons(ctx, reader, items); err != nil {
		return nil, err
	}
	return items, nil
}

// ListTaskFilterOptions 只从当前主体可读任务中提取候选值，候选名称使用提交时冻结的展示事实。
// 名称缺失（对象已删除且无冻结名称）时以标识兜底，不反查当前配置。
func (s *Store) ListTaskFilterOptions(ctx context.Context, input TaskListQuery) (TaskListFilterOptions, error) {
	if s == nil || s.db == nil {
		return TaskListFilterOptions{}, errors.New("SQLite store is nil")
	}
	scope := TaskListQuery{SubjectID: input.SubjectID, GlobalRead: input.GlobalRead, OwnedOnly: input.OwnedOnly}
	predicate, args, err := buildTaskListPredicate(scope)
	if err != nil {
		return TaskListFilterOptions{}, err
	}
	// 四个候选维度共享同一份授权集合，避免重复读取和鉴权整个任务历史。
	rows, err := s.db.QueryContext(ctx, `WITH visible AS MATERIALIZED (
		SELECT t.data_source_id, f.data_source_name, t.node_id, f.node_name, t.creator_subject_id,
			creator.display_name, f.environment FROM tasks t `+taskListDisplayJoins+` WHERE `+predicate+`
	)
	SELECT 'source', id, label FROM (
		SELECT data_source_id AS id, MAX(data_source_name) AS label FROM visible GROUP BY data_source_id ORDER BY label, id LIMIT ?)
	UNION ALL SELECT 'node', id, label FROM (
		SELECT node_id AS id, MAX(node_name) AS label FROM visible GROUP BY node_id ORDER BY label, id LIMIT ?)
	UNION ALL SELECT 'creator', id, label FROM (
		SELECT creator_subject_id AS id, MAX(display_name) AS label FROM visible GROUP BY creator_subject_id ORDER BY label, id LIMIT ?)
	UNION ALL SELECT 'environment', environment, NULL FROM (
		SELECT DISTINCT environment FROM visible WHERE environment IS NOT NULL ORDER BY environment)`,
		append(args, taskListFilterOptionLimit, taskListFilterOptionLimit, taskListFilterOptionLimit)...)
	if err != nil {
		return TaskListFilterOptions{}, fmt.Errorf("read task filter options: %w", err)
	}
	defer rows.Close()
	options := TaskListFilterOptions{
		DataSources: []TaskListFilterOption{}, Nodes: []TaskListFilterOption{}, Creators: []TaskListFilterOption{}, Environments: []string{},
	}
	for rows.Next() {
		var kind string
		var option TaskListFilterOption
		var label sql.NullString
		if err := rows.Scan(&kind, &option.ID, &label); err != nil {
			return TaskListFilterOptions{}, err
		}
		option.Label = label.String
		switch kind {
		case "source":
			options.DataSources = append(options.DataSources, option)
		case "node":
			options.Nodes = append(options.Nodes, option)
		case "creator":
			options.Creators = append(options.Creators, option)
		case "environment":
			options.Environments = append(options.Environments, option.ID)
		}
	}
	return options, rows.Err()
}

// insertTaskDisplayFacts 在提交事务内冻结当前数据源与节点的展示名称。
// 只读取名称与环境，不复制连接、路径或凭据；对象不存在时保存空值。
func insertTaskDisplayFacts(ctx context.Context, tx *sql.Tx, taskID, dataSourceID, nodeID, capturedAt string) error {
	_, err := tx.ExecContext(ctx, `
        INSERT INTO task_display_facts(task_id, data_source_name, environment, node_name, captured_at)
        SELECT ?, (SELECT display_name FROM data_sources WHERE data_source_id = ?),
               (SELECT environment FROM data_sources WHERE data_source_id = ?),
               (SELECT display_name FROM execution_nodes WHERE node_id = ?), ?`,
		taskID, dataSourceID, dataSourceID, nodeID, capturedAt)
	if err != nil {
		return fmt.Errorf("freeze task display facts: %w", err)
	}
	return nil
}
