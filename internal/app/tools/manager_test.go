package tools

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tuxbuddy/ai-service/internal/conf"
)

// resolveAgentID 走 manage-service quick-search：参数名是 keyword，
// 实例视图 id 为 JSON number；应精确匹配 ip 字段。
func TestManagerResolveAgentID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/instances/quick-search" {
			t.Errorf("path=%s", r.URL.Path)
		}
		if got := r.URL.Query().Get("keyword"); got != "10.0.0.10" {
			t.Errorf("keyword=%q want 10.0.0.10（manage-service 无 q 参数）", got)
		}
		// LIKE 检索返回多条，含近邻行；命中行的 id 是数字。
		_, _ = w.Write([]byte(`{"code":0,"message":"","data":{"list":[
			{"id":7,"ip":"10.0.0.10","hostname":"node-a"},
			{"id":8,"ip":"10.0.0.100","hostname":"node-b"}
		]}}`))
	}))
	defer srv.Close()

	c := NewManagerClient(&conf.IntegrationConfig{ManagerBaseURL: srv.URL})
	id, err := c.resolveAgentID(context.Background(), nil, "", "10.0.0.10")
	if err != nil {
		t.Fatalf("resolveAgentID: %v", err)
	}
	if id != "7" {
		t.Fatalf("id=%q want 7（精确匹配 ip，解析数字 id）", id)
	}
}
