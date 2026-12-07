package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

func Test固定测试源请求保留连接场景并限制范围(t *testing.T) {
	for _, test := range []struct {
		name, action, kind, username, expectedKind, expectedCluster string
		rejected                                                    bool
	}{
		{"WSL代理含集群", "wsl-source-request", "ODP", "synthetic-user@tenant#cluster", "ODP", "cluster", false},
		{"WSL直连", "wsl-source-request", "OBSERVER_DIRECT", "synthetic-user@tenant", "OBSERVER_DIRECT", "", false},
		{"旁路固定直连", "direct-source-request", "ODP", "synthetic-user@tenant", "OBSERVER_DIRECT", "", false},
		{"拒绝未知场景", "wsl-source-request", "ARBITRARY", "synthetic-user@tenant", "", "", true},
		{"拒绝旁路代理集群", "direct-source-request", "ODP", "synthetic-user@tenant#cluster", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload := input{Action: test.action, RunID: strings.Repeat("a", 32), Database: "odo_e2e_20261105_aaaaaaaaaaaa", Host: "127.0.0.1", Port: 2881, ConnectionKind: test.kind, Username: test.username, Password: []byte("synthetic-only-quote\"-slash\\-中文")}
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			original := os.Stdout
			os.Stdout = writer
			defer func() { os.Stdout = original; _ = reader.Close(); _ = writer.Close() }()
			err = directSourceRequest(payload)
			os.Stdout = original
			_ = writer.Close()
			content, readErr := io.ReadAll(io.LimitReader(reader, 16385))
			if readErr != nil || len(content) > 16384 {
				t.Fatal("固定请求输出超出边界")
			}
			if test.rejected {
				if err == nil || len(content) != 0 {
					t.Fatal("范围外请求未在输出前拒绝")
				}
				return
			}
			var value map[string]any
			if err != nil || json.Unmarshal(content, &value) != nil {
				t.Fatal("固定请求不能解析")
			}
			if value["environment"] != "TEST" || value["connectionKind"] != test.expectedKind || value["clusterName"] != test.expectedCluster || value["tenantName"] != "tenant" || value["username"] != "synthetic-user" || value["defaultDatabase"] != payload.Database || value["password"] != string(payload.Password) {
				t.Fatal("固定测试范围或请求转义发生变化")
			}
		})
	}
}
