package main

import (
	"bytes"
	"context"
	"encoding/json"
	"ldp/internal/agent/config"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func Test拒绝后重启仍为同一申请且不接受旧注册参数(t *testing.T) {
	ids := make(chan string, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			AgentID string `json:"agentId"`
		}
		if r.URL.Path != "/agent/v2/admissions:apply" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("没有通过申请端点报到")
		}
		ids <- req.AgentID
		w.WriteHeader(401)
	}))
	defer server.Close()
	env := map[string]string{config.AgentServerURLEnvironmentVariable: server.URL, config.AgentStateDirectoryEnvironmentVariable: filepath.Join(t.TempDir(), "data")}
	lookup := func(key string) (string, bool) { v, ok := env[key]; return v, ok }
	for _, args := range [][]string{{"-register"}, {"-enroll"}, {"-once"}, {"-once"}} {
		if err := runWithContext(context.Background(), args, nil, &bytes.Buffer{}, lookup); err == nil {
			t.Fatal("未拒绝")
		}
	}
	if len(ids) != 2 {
		t.Fatal("报到次数异常")
	}
	if id := <-ids; id == "" || id != <-ids {
		t.Fatal("改变了身份")
	}
}
