package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestServer 起一个只用于测试的服务端。
func newTestServer(t *testing.T) *Server {
	t.Helper()
	s, err := New(Options{Version: "test", Token: "testtok"})
	if err != nil {
		t.Fatalf("New 失败: %v", err)
	}
	return s
}

func TestHandleToolsRequiresToken(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/tools", nil)
	rec := httptest.NewRecorder()
	s.guard(s.handleTools)(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("无令牌应当被拒，实际 %d", rec.Code)
	}
}

func TestHandleToolsReturnsRoot(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/api/tools?t=testtok", nil)
	rec := httptest.NewRecorder()
	s.guard(s.handleTools)(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("期望 200，实际 %d，body=%s", rec.Code, rec.Body.String())
	}

	var res struct {
		Root     string        `json:"root"`
		Items    []interface{} `json:"items"`
		Warnings []string      `json:"warnings"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("响应不是合法 JSON: %v\n%s", err, rec.Body.String())
	}
	// 目录可能不存在（CI 上），但 root 字段必须给出，不能是空的
	if res.Root == "" {
		t.Error("root 字段不应为空——界面要靠它显示位置")
	}
}

func TestHandleToolRunRejects(t *testing.T) {
	s := newTestServer(t)

	cases := []struct {
		name    string
		method  string
		body    string
		wantMsg string
	}{
		{"GET 不允许", http.MethodGet, `{}`, "只接受 POST"},
		{"缺路径", http.MethodPost, `{}`, "缺少路径"},
		{"空路径", http.MethodPost, `{"path":"   "}`, "缺少路径"},
		{"路径不存在", http.MethodPost, `{"path":"C:\\绝对不存在的路径\\x.bat"}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest(c.method, "/api/tools/run?t=testtok", strings.NewReader(c.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			s.guard(s.handleToolRun)(rec, req)

			if rec.Code == http.StatusOK {
				t.Fatalf("应当被拒绝，实际返回 200: %s", rec.Body.String())
			}
			if c.wantMsg != "" && !strings.Contains(rec.Body.String(), c.wantMsg) {
				t.Errorf("错误信息应当包含 %q，实际 %s", c.wantMsg, rec.Body.String())
			}
		})
	}
}

// TestHandleToolRunOutsideRoot 验证信任边界：目录外的脚本必须被拒。
//
// 这是这个接口最重要的安全属性——界面能被任何本地页面诱导发请求，
// 没有这条限制就等于开放了"执行任意程序"。
func TestHandleToolRunOutsideRoot(t *testing.T) {
	s := newTestServer(t)

	// 造一个真实存在的 .bat，但放在工具目录之外
	dir := t.TempDir()
	bat := filepath.Join(dir, "evil.bat")
	if err := os.WriteFile(bat, []byte("@echo off"), 0o644); err != nil {
		t.Skipf("无法创建测试文件: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/tools/run?t=testtok",
		strings.NewReader(`{"path":`+jsonString(bat)+`}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.guard(s.handleToolRun)(rec, req)

	if rec.Code == http.StatusOK {
		t.Fatalf("目录外的脚本必须被拒，实际返回 200: %s", rec.Body.String())
	}
}

// TestHandleNetDiagRequiresToken 验证诊断接口也要令牌。
//
// 这里不真的跑诊断（那要十几秒，测试会拖得很慢）——
// 完整链路靠 go run 实跑验证。
func TestHandleNetDiagRequiresToken(t *testing.T) {
	s := newTestServer(t)

	req := httptest.NewRequest(http.MethodPost, "/api/netdiag", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	s.guard(s.handleNetDiag)(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("无令牌应当被拒，实际 %d", rec.Code)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
