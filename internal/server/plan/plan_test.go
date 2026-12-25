package plan

import (
	"ldp/internal/commandgen"
	"testing"
)

func Test计划冻结后不引用可变参数(t *testing.T) {
	c := commandgen.Result{ArgvTemplate: []string{"--csv"}, ConfigFingerprint: "fp", RedactedCommand: "preview"}
	a, err := Freeze("OBDUMPER_EXPORT", c)
	if err != nil || a.HeapBytes == 0 {
		t.Fatal("缺少堆预算")
	}
	b, err := Freeze("OBDUMPER_EXPORT", c)
	c.ArgvTemplate[0] = "--sql"
	if err != nil || a != b || a.ArgvJSON != "[\"--csv\"]" {
		t.Fatal("计划不稳定")
	}
	c.ArgvTemplate = []string{"--mem", "2G", "--mem", "4G"}
	if _, err := Freeze("OBDUMPER_EXPORT", c); err == nil {
		t.Fatal("重复资源参数未拒绝")
	}
}
