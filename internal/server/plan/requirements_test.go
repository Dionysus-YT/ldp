package plan

import (
	"encoding/json"
	"ldp/internal/server/operation"
	"strings"
	"testing"
)

func Test冻结要求与租约隔离(t *testing.T) {
	for _, tc := range []struct {
		kind                    string
		remote                  bool
		checks                  int
		input, output, evidence string
	}{
		{"OBDUMPER_EXPORT", false, 7, "DATABASE_SELECTION", "LOCAL_FILES", "EXPORT_ARTIFACTS"},
		{"OBDUMPER_EXPORT", true, 9, "DATABASE_SELECTION", "OBJECT_STORAGE", "REMOTE_TOOL_RESULT"},
		{"OBLOADER_NORMAL_IMPORT", false, 6, "FILE_MANIFEST", "DATABASE", "IMPORT_PHASES"},
		{"OBLOADER_DIRECT_LOAD", false, 9, "SINGLE_TABLE_MANIFEST", "DATABASE", "DIRECT_LOAD_COMMIT"},
	} {
		b := Binding{TaskID: "t", NodeID: "n", SourceID: "d", ProofID: "p", Kind: tc.kind, ConfigFingerprint: "f", SnapshotJSON: "{}", ArgvJSON: `["--csv"]`, Display: "synthetic", Remote: tc.remote}
		s, err := Seal(b)
		if err != nil {
			t.Fatal(err)
		}
		var r operation.Requirements
		if json.Unmarshal([]byte(s.RequirementsJSON), &r) != nil || len(r.Checks) != tc.checks || r.Input != tc.input || r.Output != tc.output || r.Evidence != tc.evidence || r.Write != (tc.kind != operation.Export) {
			t.Fatal(tc.kind)
		}
		if again, err := Seal(b); err != nil || again != s {
			t.Fatal("计划摘要不稳定")
		}
		for _, change := range []func(*Binding){
			func(x *Binding) { x.SnapshotJSON = `{"revision":2}` }, func(x *Binding) { x.ProofID = "other" }, func(x *Binding) { x.ToolVersion = "other" }, func(x *Binding) { x.ArgvJSON = `["--sql"]` }, func(x *Binding) { x.NodeID = "other" },
		} {
			c := b
			change(&c)
			if next, err := Seal(c); err != nil || next.Digest == s.Digest {
				t.Fatal("计划未绑定变更事实")
			}
		}
		l := Lease{"a", "e", "l", 1}
		original, err := s.Envelope(l, "")
		if err != nil || len(original) != 64 || strings.Contains(s.RequirementsJSON, "synthetic") {
			t.Fatal("信封生成异常")
		}
		for _, other := range []Lease{{"b", "e", "l", 1}, {"a", "e2", "l", 1}, {"a", "e", "l2", 1}, {"a", "e", "l", 2}} {
			if v, err := s.Envelope(other, ""); err != nil || v == original {
				t.Fatal("租约绑定缺失")
			}
		}
	}
}
