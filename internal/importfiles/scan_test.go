package importfiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"ldp/internal/importdomain"
)

func Test大文件分片仍全量校验并识别同大小同时间改写(t *testing.T) {
	root := t.TempDir()
	const size = 16 << 20
	data := make([]byte, size)
	for _, name := range []string{"synthetic.0.csv", "synthetic.1.csv"} {
		if err := os.WriteFile(filepath.Join(root, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	config := importdomain.Config{FilePath: root, Content: "DATA_ONLY", Format: "CSV", Scope: "ALL"}
	first, err := Scan(ctx, config, []string{root})
	hash := sha256.Sum256(data)
	if err != nil || first.TotalBytes != 2*size || len(first.Files) != 2 ||
		first.Files[0].SHA256 != hex.EncodeToString(hash[:]) || first.Files[1].SHA256 != first.Files[0].SHA256 {
		t.Fatalf("分片全量证据错误: files=%d bytes=%d err=%v", len(first.Files), first.TotalBytes, err)
	}
	path := filepath.Join(root, first.Files[0].Path)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	data[size-1] = 1
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	second, err := Scan(ctx, config, []string{root})
	if err != nil || len(second.Files) != 2 || first.Digest == second.Digest ||
		second.Files[0].Modified != first.Files[0].Modified || second.Files[0].SHA256 == first.Files[0].SHA256 ||
		second.Files[1] != first.Files[1] {
		t.Fatalf("同尺寸和时间戳的内容变化未被完整识别: %v", err)
	}
}

func Test输入清单按格式内容筛选并可复核(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"synthetic_table.csv", "synthetic_table.0.csv", "synthetic_table-schema.sql", "synthetic_table.dat", "ignored.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := importdomain.Config{FilePath: root, Content: "DDL_AND_DATA", Format: "CSV", Scope: "ALL"}
	m, err := Scan(context.Background(), c, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if m.FileCount != 3 || !m.Valid(c) {
		t.Fatal("清单未准确包含定义和数据")
	}
	m.Files[0].SHA256 = "bad"
	if m.Valid(c) {
		t.Fatal("篡改清单未拒绝")
	}
	c.Content = "DATA_ONLY"
	c.Format = "CUT"
	m, err = Scan(context.Background(), c, []string{root})
	if err != nil || m.FileCount != 1 {
		t.Fatal("CUT 默认后缀应为 dat")
	}
}

func Test辅助清单变化使冻结摘要失效且不冒充数据文件(t *testing.T) {
	root := t.TempDir()
	c := importdomain.Config{FilePath: root, Content: "DATA_ONLY", Format: "CSV", Scope: "ALL"}
	_ = os.WriteFile(filepath.Join(root, "synthetic.csv"), []byte("1,synthetic\n"), 0600)
	_ = os.WriteFile(filepath.Join(root, ".MANIFEST.bin"), []byte("synthetic-metadata"), 0600)
	first, err := Scan(context.Background(), c, []string{root})
	if err != nil || first.FileCount != 1 || first.MetadataDigest == "" || !first.Valid(c) {
		t.Fatal("辅助清单未绑定", err)
	}
	_ = os.WriteFile(filepath.Join(root, ".MANIFEST.bin"), []byte("changed-metadata"), 0600)
	second, err := Scan(context.Background(), c, []string{root})
	if err != nil || second.Digest == first.Digest {
		t.Fatal("辅助清单变化未使证据失效", err)
	}
	first.MetadataDigest = "invalid"
	if first.Valid(c) {
		t.Fatal("损坏辅助摘要被接受")
	}
}

func Test普通导入SQL区分结构文件与数据文件(t *testing.T) {
	root := t.TempDir()
	c := importdomain.Config{FilePath: root, Content: "DATA_ONLY", Format: "SQL", Scope: "ALL"}
	for _, name := range []string{"sample-schema.sql", "sample.sql"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("-- synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
		m, err := Scan(context.Background(), c, []string{root})
		if name == "sample-schema.sql" {
			if !errors.Is(err, ErrIncompleteInput) {
				t.Fatal("仅结构文件不应满足 SQL 数据导入")
			}
		} else if err != nil || !m.Valid(c) || m.FileCount != 1 || m.Files[0].Path != name {
			t.Fatal("匹配的 SQL 数据文件未通过集合检查")
		}
	}
}

func Test输入越界空匹配取消与链接失败关闭(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	c := importdomain.Config{FilePath: outside, Content: "DATA_ONLY", Format: "CSV", Scope: "ALL"}
	if _, err := Scan(context.Background(), c, []string{root}); !errors.Is(err, ErrInputPathUnavailable) {
		t.Fatal("允许根目录被绕过")
	}
	c.FilePath = filepath.Join(root, "missing")
	if _, err := Scan(context.Background(), c, []string{root}); !errors.Is(err, ErrInputPathUnavailable) {
		t.Fatal("不可访问的输入路径不应被误报为文件格式不匹配")
	}
	c.FilePath = root
	if _, err := Scan(context.Background(), c, []string{root}); err == nil {
		t.Fatal("空匹配被接受")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Scan(ctx, c, []string{root}); err == nil {
		t.Fatal("取消后继续扫描")
	}
	target := filepath.Join(outside, "synthetic.csv")
	if err := os.WriteFile(target, []byte("synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "synthetic.csv")); err == nil {
		if _, err := Scan(context.Background(), c, []string{root}); err == nil {
			t.Fatal("链接未拒绝")
		}
	}
}
