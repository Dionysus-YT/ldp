package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ob-data-orch/internal/credential"
	"ob-data-orch/internal/deployment"
)

func TestServeWithoutSettingsDoesNotExposeLocalIdentity(t *testing.T) {
	directory := t.TempDir()
	os.MkdirAll(filepath.Join(directory, "data"), 0700)
	os.WriteFile(filepath.Join(directory, "data", "settings.json"), []byte("{"), 0600)
	err := serve(context.Background(), directory, filepath.Join(directory, "data"))
	if err == nil {
		t.Fatal("缺少首次配置不能启动匿名控制面")
	}
	content, err := os.ReadFile(filepath.Join(directory, "logs", "ldp_server.log"))
	if err != nil || !strings.Contains(string(content), "error_code=SETTINGS_INVALID") {
		t.Fatal("损坏配置应记录独立的安全原因", err)
	}
}

func Test数据库已存在但根密钥缺失时记录独立原因(t *testing.T) {
	directory := t.TempDir()
	data := filepath.Join(directory, "data")
	if _, err := deployment.OpenSettings(data, strings.NewReader("https://127.0.0.1:18443\nsynthetic-root-key-test\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "local-mvp.db"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := serve(context.Background(), directory, data); !errors.Is(err, errRootKeyMissing) {
		t.Fatal("已有数据库缺少根密钥时启动应失败关闭", err)
	}
	content, err := os.ReadFile(filepath.Join(directory, "logs", "ldp_server.log"))
	if err != nil || !strings.Contains(string(content), "根密钥缺失") || !strings.Contains(string(content), "error_code=ROOT_KEY_MISSING") {
		t.Fatal("缺少根密钥日志应提供独立的中文原因和错误码", err)
	}
}

func Test启动失败按初始化模块给出独立原因(t *testing.T) {
	for _, test := range []struct {
		name, stage, code, message string
		prepare                    func(t *testing.T, data string)
	}{
		{"控制面CA缺少配套密钥", "tls", "SERVER_TRUST_MATERIAL_INCOMPLETE", "CA 与签名密钥缺少其中一项", func(t *testing.T, data string) {
			if err := os.WriteFile(filepath.Join(data, "ldp_server-ca.pem"), []byte("synthetic-ca-content"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"控制面CA格式损坏", "tls", "CA_PEM_FORMAT_INVALID", "未通过单张 PEM 证书格式校验", func(t *testing.T, data string) {
			if _, err := deployment.TLSConfig(data, "https://127.0.0.1:18443"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, "ldp_server-ca.pem"), []byte("synthetic-invalid-pem"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"根密钥格式损坏", "credential", "ROOT_KEY_FORMAT_INVALID", "受保护根密钥文件无法解析", func(t *testing.T, data string) {
			if err := os.WriteFile(filepath.Join(data, "local-mvp-root-key.json"), []byte("synthetic-key-content"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"数据库文件不是SQLite", "database", "SQLITE_INVALID_FILE", "不是有效的 SQLite 数据库", func(t *testing.T, data string) {
			key, err := credential.LoadOrCreateRootKey(filepath.Join(data, "local-mvp-root-key.json"), "local-mvp-root-v1")
			if err != nil {
				t.Fatal(err)
			}
			credential.Zero(key)
			if err := os.WriteFile(filepath.Join(data, "local-mvp.db"), []byte(strings.Repeat("synthetic-invalid-database\n", 200)), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"网页入口缺失", "routes", "FILE_NOT_FOUND", "无法读取网页入口 web/index.html", func(*testing.T, string) {}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			data := filepath.Join(root, "data")
			if _, err := deployment.OpenSettings(data, strings.NewReader("https://127.0.0.1:18443\nsynthetic-settings-password\n"), io.Discard); err != nil {
				t.Fatal(err)
			}
			test.prepare(t, data)
			if err := serve(context.Background(), root, data); err == nil {
				t.Fatal("故障夹具意外启动")
			}
			content, err := os.ReadFile(filepath.Join(root, "logs", "ldp_server.log"))
			if err != nil {
				t.Fatal(err)
			}
			line := string(content)
			if !strings.Contains(line, "stage="+test.stage) || !strings.Contains(line, "error_code="+test.code) ||
				!strings.Contains(line, test.message) || strings.Contains(line, "service.listening") || strings.Contains(line, "synthetic-") {
				t.Fatalf("启动诊断不符\n%s", line)
			}
			t.Log(strings.TrimSpace(line))
		})
	}
}

func TestDevelopmentRestartPreservesDataAndTrust(t *testing.T) {
	directory := t.TempDir()
	data := filepath.Join(directory, "data")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	settings, err := deployment.OpenSettings(data, strings.NewReader(fmt.Sprintf("https://127.0.0.1:%d\nsynthetic-development-password\n", port)), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	// 开启真实能力仅验证服务组装，测试没有数据源、任务或外部端点，不触发探测或工具。
	settings.RealExecutionEnabled = true
	content, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "settings.json"), content, 0600); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(directory, "web"), 0700)
	os.WriteFile(filepath.Join(directory, "web/index.html"), []byte("local-mvp-csrf-v1"), 0600)
	var trust string
	for cycle := 0; cycle < 2; cycle++ {
		os.Remove(filepath.Join(directory, "dev.stop"))
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- serveWithDevelopment(ctx, directory, data, "http://127.0.0.1:15173") }()
		ready := false
		for attempt := 0; attempt < 400; attempt++ {
			select {
			case err := <-done:
				cancel()
				t.Fatalf("合成开发控制面在健康检查前退出: %v", err)
			default:
			}
			if deployment.CheckHealth(data) == nil {
				ready = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ready {
			cancel()
			t.Fatal("开发控制面未健康启动")
		}
		ca, err := os.ReadFile(filepath.Join(data, "ldp_server-ca.pem"))
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if cycle == 0 {
			trust = string(ca)
		} else if trust != string(ca) {
			cancel()
			t.Fatal("重启改变信任根")
		}
		os.WriteFile(filepath.Join(directory, "dev.stop"), nil, 0600)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			cancel()
			t.Fatal("开发进程未正常停止")
		}
		cancel()
		if _, err := os.Stat(filepath.Join(data, "local-mvp.db")); err != nil {
			t.Fatal("开发数据库丢失")
		}
	}
	content, err = os.ReadFile(filepath.Join(directory, "logs", "ldp_server.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(content), "event=service.listening ") != 2 || strings.Count(string(content), "event=service.stopped ") != 2 ||
		strings.Contains(string(content), "synthetic-development-password") {
		t.Fatalf("重启日志缺少已确认的监听或停止记录，或包含敏感输入")
	}
}

func Test监听失败不记录启动成功(t *testing.T) {
	directory := t.TempDir()
	data := filepath.Join(directory, "data")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if _, err := deployment.OpenSettings(data, strings.NewReader("https://"+listener.Addr().String()+"\nsynthetic-listen-password\n"), io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(directory, "web"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "web", "index.html"), []byte("local-mvp-csrf-v1"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := serveWithDevelopment(ctx, directory, data, "http://127.0.0.1:15173"); err == nil {
		t.Fatal("占用监听端口后控制面必须返回失败")
	}
	content, err := os.ReadFile(filepath.Join(directory, "logs", "ldp_server.log"))
	if err != nil {
		t.Fatal(err)
	}
	if logs := string(content); !strings.Contains(logs, "监听端口已被占用") ||
		!strings.Contains(logs, "error_code=LISTEN_ADDRESS_IN_USE") ||
		!strings.Contains(logs, "listen_address="+listener.Addr().String()) ||
		strings.Contains(logs, "cause_code=UNCLASSIFIED") ||
		strings.Contains(logs, "event=service.listening") {
		t.Fatalf("端口占用诊断不符\n%s", content)
	}
}
