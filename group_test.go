package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGroupStoreLifecycleAndPersistence(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	conn, err := st.UpsertConnection(Connection{
		Name: "测试库", Type: "mysql", Host: "127.0.0.1", Port: 3306, Database: "testdb", Username: "u",
	}, "pw", true)
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	groups, err := st.AddGroup("云母带")
	if err != nil || len(groups) != 1 || groups[0] != "云母带" {
		t.Fatalf("AddGroup: groups=%v err=%v", groups, err)
	}
	// 幂等与非法名称
	if _, err := st.AddGroup("云母带"); err != nil || len(st.Groups()) != 1 {
		t.Fatalf("duplicate AddGroup should be idempotent: %v %v", st.Groups(), err)
	}
	if _, err := st.AddGroup("   "); err == nil {
		t.Fatal("empty group name should fail")
	}
	if _, err := st.AddGroup(strings.Repeat("长", 41)); err == nil {
		t.Fatal(">40 rune group name should fail")
	}

	m1, err := st.AddMonitor(Monitor{ConnectionID: conn.ID, Table: "t1", Column: "ts", WarnMinutes: 10, TimeoutMinutes: 20, Enabled: true})
	if err != nil {
		t.Fatalf("AddMonitor m1: %v", err)
	}
	if m1.Group != "" {
		t.Fatalf("default group should be empty, got %q", m1.Group)
	}
	// AddMonitor 直接带新分组时自动登记
	m2, err := st.AddMonitor(Monitor{ConnectionID: conn.ID, Table: "t2", Column: "ts", Group: " 风电一期 ", WarnMinutes: 10, TimeoutMinutes: 20, Enabled: true})
	if err != nil || m2.Group != "风电一期" {
		t.Fatalf("AddMonitor m2 group=%q err=%v", m2.Group, err)
	}
	if g := st.Groups(); len(g) != 2 || g[1] != "风电一期" {
		t.Fatalf("auto registered groups = %v", g)
	}

	// 批量设置分组（含不存在的 ID 不影响已有项计数；新分组自动登记）
	n, _, err := st.BatchSetMonitorGroup([]string{m1.ID, "missing-id"}, "云母带")
	if err != nil || n != 1 {
		t.Fatalf("BatchSetMonitorGroup: n=%d err=%v", n, err)
	}
	// 未传 group 的启用状态更新不能清掉分组
	enabled := false
	if _, err := st.UpdateMonitor(m1.ID, func(m *Monitor) error { m.Enabled = enabled; return nil }); err != nil {
		t.Fatal(err)
	}
	gotMons := st.Snapshot().Monitors
	for _, m := range gotMons {
		if m.ID == m1.ID && m.Group != "云母带" {
			t.Fatalf("group lost after partial update: %q", m.Group)
		}
	}
	// 显式空字符串取消分组
	empty := ""
	if _, err := st.UpdateMonitor(m1.ID, func(m *Monitor) error { m.Group = empty; return nil }); err != nil {
		t.Fatal(err)
	}

	// 重命名同步组内监控项；重名拒绝
	n, _, err = st.BatchSetMonitorGroup([]string{m1.ID}, "风电一期")
	if err != nil || n != 1 {
		t.Fatalf("assign m1 to 风电一期: n=%d err=%v", n, err)
	}
	groups, err = st.AddGroup("已存在")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.RenameGroup("风电一期", "已存在"); err == nil {
		t.Fatal("rename to existing group should fail")
	}
	groups, err = st.RenameGroup("风电一期", "风电北区")
	if err != nil {
		t.Fatalf("RenameGroup: %v", err)
	}
	if len(groups) != 3 || groups[1] != "风电北区" {
		t.Fatalf("renamed groups order wrong: %v", groups)
	}
	for _, m := range st.Snapshot().Monitors {
		if m.ID == m2.ID && m.Group != "风电北区" {
			t.Fatalf("m2 group not renamed: %q", m.Group)
		}
	}

	// 重启后从磁盘读回一致（证明已持久化而非仅内存生效）
	st2, err := NewStore(dir)
	if err != nil {
		t.Fatalf("reopen NewStore: %v", err)
	}
	if strings.Join(st2.Groups(), ",") != "云母带,风电北区,已存在" {
		t.Fatalf("persisted groups mismatch: %v", st2.Groups())
	}

	// 删除分组保留监控项并改为未分组
	afterDel, err := st2.DeleteGroup("风电北区")
	if err != nil {
		t.Fatalf("DeleteGroup: %v", err)
	}
	if containsStr(afterDel, "风电北区") {
		t.Fatalf("group still exists after delete: %v", afterDel)
	}
	foundM2 := false
	for _, m := range st2.Snapshot().Monitors {
		if m.ID == m2.ID {
			foundM2 = true
			if m.Group != "" {
				t.Fatalf("m2 group should be cleared after group delete, got %q", m.Group)
			}
		}
	}
	if !foundM2 {
		t.Fatal("monitor must not be deleted with its group")
	}
}

func TestGroupHTTPAuthAndPublicStatus(t *testing.T) {
	dir := t.TempDir()
	st, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := st.UpsertConnection(Connection{
		Name: "测试库", Type: "mysql", Host: "127.0.0.1", Port: 3306, Database: "testdb", Username: "u",
	}, "pw", true)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewServer(st, NewChecker(st)).Handler()

	req := func(method, path string, body any, cookie *http.Cookie) (*httptest.ResponseRecorder, *http.Cookie) {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		r := httptest.NewRequest(method, path, &buf)
		r.Header.Set("Content-Type", "application/json")
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		for _, c := range w.Result().Cookies() {
			if c.Name == authCookieName {
				return w, c
			}
		}
		return w, nil
	}

	// 设置访问口令
	if err := st.UpdateSettings(30, 30, "127.0.0.1:0", "secret-pass", false); err != nil {
		t.Fatal(err)
	}
	// 未登录访问分组/批量接口一律 401，且无副作用
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/groups"},
		{"POST", "/api/groups"},
		{"PUT", "/api/groups/a"},
		{"DELETE", "/api/groups/a"},
		{"POST", "/api/monitors/batch-group"},
	} {
		w, _ := req(tc.method, tc.path, map[string]any{"name": "x"}, nil)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401", tc.method, tc.path, w.Code)
		}
	}
	if len(st.Groups()) != 0 {
		t.Fatalf("unauthorized writes must have no side effect: %v", st.Groups())
	}

	// 登录拿 Cookie 后正常创建分组与添加带分组的监控项
	w, cookie := req("POST", "/api/login", map[string]any{"password": "secret-pass"}, nil)
	if w.Code != http.StatusOK || cookie == nil {
		t.Fatalf("login failed: %d %s", w.Code, w.Body.String())
	}
	w, _ = req("POST", "/api/groups", map[string]any{"name": "原料车间"}, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("add group with auth = %d: %s", w.Code, w.Body.String())
	}

	w, _ = req("POST", "/api/monitors", map[string]any{
		"connectionId": conn.ID, "table": "t_a", "column": "ts", "group": "原料车间", "warnMinutes": 5, "timeoutMinutes": 10,
	}, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("add monitor with group = %d: %s", w.Code, w.Body.String())
	}
	var addResp struct {
		Monitor Monitor `json:"monitor"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &addResp)
	mid := addResp.Monitor.ID

	// 清空分组的边界：显式传 "" 清空，不修改时不传
	w, _ = req("PUT", "/api/monitors/"+mid, map[string]any{"group": ""}, cookie)
	if w.Code != http.StatusOK || st.Snapshot().Monitors[0].Group != "" {
		t.Fatalf("clear group failed: %d %s", w.Code, w.Body.String())
	}
	w, _ = req("PUT", "/api/monitors/"+mid, map[string]any{"group": "原料车间"}, cookie)
	if w.Code != http.StatusOK {
		t.Fatal("reassign group failed")
	}

	// 批量接口：空 ID 报错，URL 编码中文组名重命名/删除可用
	w, _ = req("POST", "/api/monitors/batch-group", map[string]any{"ids": []string{}, "group": "x"}, cookie)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty batch ids should be 400, got %d", w.Code)
	}
	w, _ = req("PUT", "/api/groups/"+url.PathEscape("原料车间"), map[string]any{"name": "原料A组"}, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("rename via URL escaped path failed: %d %s", w.Code, w.Body.String())
	}
	if st.Snapshot().Monitors[0].Group != "原料A组" {
		t.Fatalf("monitor group not renamed via API: %q", st.Snapshot().Monitors[0].Group)
	}

	// 公开 /api/status 无口令可看，并携带 groups 和每项 group
	w, _ = req("GET", "/api/status", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("public status blocked: %d", w.Code)
	}
	var statusBody struct {
		Groups   []string `json:"groups"`
		Monitors []struct {
			ID    string `json:"id"`
			Group string `json:"group"`
		} `json:"monitors"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &statusBody); err != nil {
		t.Fatal(err)
	}
	if len(statusBody.Groups) != 1 || statusBody.Groups[0] != "原料A组" {
		t.Fatalf("public status groups = %v", statusBody.Groups)
	}
	foundStatus := false
	for _, m := range statusBody.Monitors {
		if m.ID == mid {
			foundStatus = true
			if m.Group != "原料A组" {
				t.Fatalf("status monitor group = %q", m.Group)
			}
		}
	}
	if !foundStatus {
		t.Fatal("monitor missing in /api/status")
	}

	// config.json 中已落盘 group 字段
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || !strings.Contains(string(raw), "原料A组") {
		t.Fatalf("group not persisted in config.json: err=%v", err)
	}

	// 删除分组后组内监控项回到未分组
	w, _ = req("DELETE", "/api/groups/"+url.PathEscape("原料A组"), nil, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("delete group failed: %d %s", w.Code, w.Body.String())
	}
	w, _ = req("GET", "/api/status", nil, nil)
	var statusAfterDel struct {
		Groups   []string `json:"groups"`
		Monitors []struct {
			ID    string `json:"id"`
			Group string `json:"group"`
		} `json:"monitors"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &statusAfterDel)
	if len(statusAfterDel.Groups) != 0 || statusAfterDel.Monitors[0].Group != "" {
		t.Fatalf("status after delete group: groups=%v mons=%+v", statusAfterDel.Groups, statusAfterDel.Monitors)
	}
}
