package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ldp/internal/executionbudget"
	"ldp/internal/importdomain"
	"ldp/internal/importfiles"
)

// 只计数据库调用次数，不记录语句参数或内容。
type measuredDriver struct {
	base  driver.Driver
	dsn   string
	calls atomic.Int64
	phase writePhase
}

func (c *measuredDriver) Driver() driver.Driver { return c.base }
func (c *measuredDriver) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &measuredConn{conn, &c.calls, &c.phase}, nil
}

type measuredConn struct {
	driver.Conn
	calls *atomic.Int64
	phase *writePhase
}

func (c *measuredConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	p := c.phase
	p.begin = time.Now()
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
	p.ready = time.Now()
	if err != nil {
		return nil, err
	}
	return &measuredTx{tx, p}, nil
}
func (c *measuredConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	defer c.phase.sqlCall(c.calls.Add(1), time.Now())
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c *measuredConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	defer c.phase.sqlCall(c.calls.Add(1), time.Now())
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

// 固定负载串行执行。驱动时间界限包含调度等待，不记录语句和参数。
type writePhase struct {
	begin, ready, commit, done time.Time
	sql, max                   time.Duration
	ordinal                    int64
}

func (p *writePhase) sqlCall(n int64, start time.Time) {
	d := time.Since(start)
	p.sql += d
	if d > p.max {
		p.max = d
		p.ordinal = n
	}
}

// 独立定时器观察同一进程的调度停顿，结束时等待采样退出。
func watchScheduler(t *testing.T) *atomic.Int64 {
	var gap atomic.Int64
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(time.Millisecond)
		defer ticker.Stop()
		prev := time.Now()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				now := time.Now()
				d := now.Sub(prev).Microseconds()
				if d > gap.Load() {
					gap.Store(d)
				}
				prev = now
			}
		}
	}()
	t.Cleanup(func() { close(done); <-stopped })
	return &gap
}

type measuredTx struct {
	driver.Tx
	phase *writePhase
}

func (tx *measuredTx) Commit() error {
	tx.phase.commit = time.Now()
	err := tx.Tx.Commit()
	tx.phase.done = time.Now()
	return err
}
func countCalls(t *testing.T, s *Store) *measuredDriver {
	var seq int
	var name, path string
	if err := s.db.QueryRow("PRAGMA database_list").Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	c := &measuredDriver{base: s.db.Driver(), dsn: sqliteDSN(path, "")}
	original := s.db
	s.db = sql.OpenDB(c)
	t.Cleanup(func() { s.db.Close(); s.db = original })
	return c
}

// 仅显式运行固定合成样本，不对不同机器设绝对时间阈值。
func Test架构固定负载(t *testing.T) {
	if os.Getenv("LDP_SYNTHETIC_PROFILE") != "1" {
		t.Skip("按需运行")
	}
	ctx := context.Background()
	s, _ := openTestStore(t)
	seedBudgetNode(t, s, 256*executionbudget.GiB)
	calls := countCalls(t, s)
	s.db.SetMaxOpenConns(4)
	var mode string
	var syncLevel int
	if s.db.QueryRow("PRAGMA journal_mode").Scan(&mode) != nil || mode != "wal" || s.db.QueryRow("PRAGMA synchronous").Scan(&syncLevel) != nil || syncLevel != 2 {
		t.Fatal("要求 WAL 与 FULL")
	}
	var probe *os.File
	var gap *atomic.Int64
	if os.Getenv("LDP_SYNTHETIC_SYNC_PROBE") == "1" {
		var err error
		probe, err = os.CreateTemp(t.TempDir(), "sync-*")
		if err != nil {
			t.Fatal(err)
		}
		defer probe.Close()
		gap = watchScheduler(t)
	}
	logs, _, svc, filter, _, _ := realLogQuery(t)
	logCalls := countCalls(t, logs)
	root := t.TempDir()
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("synthetic.%d.csv", i)), make([]byte, 1<<20), 0600); err != nil {
			t.Fatal(err)
		}
	}
	measure := func(label string, c *measuredDriver, fn func()) {
		c.calls.Store(0)
		c.phase = writePhase{}
		if gap != nil {
			gap.Store(0)
		}
		start := time.Now()
		fn()
		end := time.Now()
		t.Logf("PROFILE %s %d %d", label, end.Sub(start).Microseconds(), c.calls.Load())
		if label == "claim" || label == "submit" {
			p := c.phase
			if p.done.IsZero() || p.begin.Before(start) || p.commit.Before(p.ready) {
				t.Fatal("写事务测量不完整")
			}
			var pause int64
			if gap != nil {
				pause = gap.Load()
			}
			t.Logf("PHASE %s %d %d %d %d %d %d %d %d %d", label, p.begin.Sub(start).Microseconds(), p.ready.Sub(p.begin).Microseconds(), p.commit.Sub(p.ready).Microseconds(), p.done.Sub(p.commit).Microseconds(), end.Sub(p.done).Microseconds(), p.sql.Microseconds(), p.max.Microseconds(), p.ordinal, pause)
		}
	}
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("profile-%d", i)
		input := independentTaskProof(t, s, validTaskSubmission(id))
		measure("submit", calls, func() {
			if _, err := s.SubmitTaskIdempotent(ctx, input, "synthetic-profile-"+id, strings.Repeat("a", 64)); err != nil {
				t.Fatal(err)
			}
		})
		measure("claim", calls, func() {
			if _, ok, err := s.ClaimNextExecution(ctx, budgetClaim(id)); err != nil || !ok {
				t.Fatal("未领取", err)
			}
		})
		if probe != nil {
			if _, err := probe.Write(make([]byte, 4096)); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			if err := probe.Sync(); err != nil {
				t.Fatal(err)
			}
			t.Logf("SYNC %d", time.Since(start).Microseconds())
		}
	}
	for i := 0; i < 8; i++ {
		measure("list", calls, func() {
			items, err := s.ListTaskSummaries(ctx, TaskListQuery{SubjectID: "subject-1", Limit: 10})
			if err != nil || len(items) != 8 {
				t.Fatal("列表不完整", err)
			}
		})
		measure("log", logCalls, func() {
			page, err := svc.Query(ctx, "subject-1", filter, "")
			if err != nil || len(page.Items) != 1 {
				t.Fatal("日志不完整", err)
			}
		})
		measure("scan", calls, func() {
			m, err := importfiles.Scan(ctx, importdomain.Config{FilePath: root, Content: "DATA_ONLY", Format: "CSV", Scope: "ALL"}, []string{root})
			if err != nil || m.TotalBytes != 4<<20 {
				t.Fatal("清单不完整", err)
			}
		})
	}
}
