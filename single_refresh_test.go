package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setupSingleTestStore(t *testing.T) (*Store, []Monitor, []Connection) {
	t.Helper()
	st, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c1, err := st.UpsertConnection(Connection{Name: "业务库A", Type: "mysql", Host: "127.0.0.1", Port: 3306, Database: "db1", Username: "u", MaxConns: 1}, "pw", true)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := st.UpsertConnection(Connection{Name: "业务库B", Type: "sqlserver", Host: "127.0.0.1", Port: 1433, Database: "db2", Username: "u", MaxConns: 1}, "pw", true)
	if err != nil {
		t.Fatal(err)
	}
	var mons []Monitor
	for _, spec := range []struct {
		conn  string
		table string
		en    bool
	}{{c1.ID, "m1", true}, {c1.ID, "m2", true}, {c2.ID, "mB", true}, {c1.ID, "off1", false}} {
		m, err := st.AddMonitor(Monitor{ConnectionID: spec.conn, Table: spec.table, Column: "ts", WarnMinutes: 10, TimeoutMinutes: 120, Enabled: spec.en})
		if err != nil {
			t.Fatal(err)
		}
		mons = append(mons, m)
	}
	return st, mons, []Connection{c1, c2}
}

func TestCheckOneUpdatesOnlyTargetAndDeduplicates(t *testing.T) {
	st, mons, _ := setupSingleTestStore(t)
	ck := NewChecker(st)
	// 预置另一项缓存结果与告警状态：单项刷新不应覆盖或清空它们
	otherAge := int64(9000)
	ck.saveResult(MonitorStatus{ID: mons[1].ID, Label: "m2", Status: StatusTimeout, AgeSeconds: &otherAge, CheckedAt: "2026-12-29 09:00:00", Enabled: true})
	ck.alerter.state[mons[1].ID] = alertState{status: StatusTimeout, alerted: true}

	var m1Calls atomic.Int32
	var blockM1 atomic.Bool
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	ck.queryDB = func(ctx context.Context, db *sql.DB, dbType, schema, table, column string, timeoutSec int, freshWithinSec int64) (CheckResult, error) {
		if table == "m1" {
			m1Calls.Add(1)
			if blockM1.Load() {
				started <- struct{}{}
				<-release
			}
			return CheckResult{Latest: "2026-12-29 10:00:00", HasLatest: true, AgeSeconds: 30, HasAge: true}, nil
		}
		return CheckResult{Latest: "2026-12-29 09:00:00", HasLatest: true, AgeSeconds: 9000, HasAge: true}, nil
	}

	st1, err := ck.CheckOne(context.Background(), mons[0].ID)
	if err != nil || st1.Status != StatusNormal || st1.AgeSeconds == nil || *st1.AgeSeconds != 30 {
		t.Fatalf("CheckOne m1 = %+v err=%v", st1, err)
	}
	for _, ms := range ck.SnapshotListForTest() {
		if ms.ID == mons[1].ID && (ms.Status != StatusTimeout || ms.CheckedAt != "2026-12-29 09:00:00") {
			t.Fatalf("other monitor cache was touched: %+v", ms)
		}
	}
	if _, ok := ck.alerter.state[mons[1].ID]; !ok {
		t.Fatal("alerter state of other monitor was wiped")
	}

	// 已停用项不查库
	before := m1Calls.Load()
	stOff, err := ck.CheckOne(context.Background(), mons[3].ID)
	if err != nil || stOff.Status != "disabled" || m1Calls.Load() != before {
		t.Fatalf("disabled CheckOne: %+v calls=%d err=%v", stOff, m1Calls.Load(), err)
	}
	// 不存在项返回 ErrMonitorNotFound
	if _, err := ck.CheckOne(context.Background(), "no-such-id"); !errors.Is(err, ErrMonitorNotFound) {
		t.Fatalf("missing id err = %v", err)
	}

	// 并发 6 个请求刷同一项：合并为一次查询，6 个调用方拿到同一结果
	blockM1.Store(true)
	var wg sync.WaitGroup
	results := make([]MonitorStatus, 6)
	errs := make([]error, 6)
	wg.Add(1)
	go func() { defer wg.Done(); results[0], errs[0] = ck.CheckOne(context.Background(), mons[0].ID) }()
	<-started // 确保第一个查询已进入在途状态
	blockM1.Store(false)
	wg.Add(5)
	startGate := make(chan struct{})
	for i := 1; i < 6; i++ {
		go func(i int) {
			defer wg.Done()
			<-startGate
			results[i], errs[i] = ck.CheckOne(context.Background(), mons[0].ID)
		}(i)
	}
	close(startGate)
	// 给 5 个等待者进入在途等待的时间窗口，期间首次查询仍阻塞未完成
	time.Sleep(60 * time.Millisecond)
	close(release)
	wg.Wait()
	if m1Calls.Load() != before+1 {
		t.Fatalf("expected 1 extra query for 6 concurrent refreshes, got %d extra", m1Calls.Load()-before)
	}
	for i := range results {
		if errs[i] != nil || results[i].Status != StatusNormal || results[i].CheckedAt != results[0].CheckedAt {
			t.Fatalf("waiter %d got mismatched result: %+v err=%v", i, results[i], errs[i])
		}
	}
}

// SnapshotListForTest 复用公开快照
func (c *Checker) SnapshotListForTest() []MonitorStatus {
	l, _ := c.Snapshot()
	return l
}

func TestCheckOneRespectsConnSemaphoreAndSkipsGlobalLock(t *testing.T) {
	st, mons, _ := setupSingleTestStore(t)
	ck := NewChecker(st)

	m1Started := make(chan struct{})
	m1Release := make(chan struct{})
	m2Started := make(chan struct{}, 1)
	ck.queryDB = func(ctx context.Context, db *sql.DB, dbType, schema, table, column string, timeoutSec int, freshWithinSec int64) (CheckResult, error) {
		switch table {
		case "m1":
			close(m1Started)
			<-m1Release
		case "m2":
			m2Started <- struct{}{}
		}
		return CheckResult{Latest: "2026-12-29 10:00:00", HasLatest: true, AgeSeconds: 10, HasAge: true}, nil
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = ck.CheckOne(context.Background(), mons[0].ID) }()
	<-m1Started // m1 已占用业务库A唯一的连接槽位
	go func() { defer wg.Done(); _, _ = ck.CheckOne(context.Background(), mons[1].ID) }()

	// m2 同属业务库A且 maxConns=1，m1 未结束前不能开始查库
	select {
	case <-m2Started:
		t.Fatal("m2 started querying while m1 still holds the single DB connection slot")
	case <-time.After(80 * time.Millisecond):
	}

	// 业务库B（不同连接）不应被业务库A的慢查询或全局 checkMu 卡住，可立即单独刷新
	ctxB, cancelB := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelB()
	stB, err := ck.CheckOne(ctxB, mons[2].ID)
	if err != nil || stB.Status != StatusNormal {
		t.Fatalf("connB refresh blocked by connA: %+v err=%v", stB, err)
	}
	close(m1Release)
	wg.Wait()
	select {
	case <-m2Started:
	case <-time.After(2 * time.Second):
		t.Fatal("m2 never ran after m1 released connection slot")
	}
}

func TestSingleRefreshHTTPAuthAndStatus(t *testing.T) {
	st, mons, _ := setupSingleTestStore(t)
	ck := NewChecker(st)
	var calls atomic.Int32
	ck.queryDB = func(ctx context.Context, db *sql.DB, dbType, schema, table, column string, timeoutSec int, freshWithinSec int64) (CheckResult, error) {
		calls.Add(1)
		return CheckResult{Latest: "2026-12-29 10:00:00", HasLatest: true, AgeSeconds: 900, HasAge: true}, nil // 900s: 延迟
	}
	srv := NewServer(st, ck).Handler()
	if err := st.UpdateSettings(30, 30, "127.0.0.1:0", "pw123", false); err != nil {
		t.Fatal(err)
	}
	doReq := func(path string, cookie *http.Cookie) (*httptest.ResponseRecorder, *http.Cookie) {
		r := httptest.NewRequest("POST", path, bytes.NewReader(nil))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var c *http.Cookie
		for _, cc := range w.Result().Cookies() {
			if cc.Name == authCookieName {
				c = cc
			}
		}
		return w, c
	}

	// 无口令：401 且不发查询
	w, _ := doReq("/api/monitors/"+mons[0].ID+"/check", nil)
	if w.Code != http.StatusUnauthorized || calls.Load() != 0 {
		t.Fatalf("unauth single refresh = %d calls=%d", w.Code, calls.Load())
	}
	// 登录
	lr := httptest.NewRequest("POST", "/api/login", bytes.NewReader([]byte(`{"password":"pw123"}`)))
	lr.Header.Set("Content-Type", "application/json")
	lw := httptest.NewRecorder()
	srv.ServeHTTP(lw, lr)
	var authCookie *http.Cookie
	for _, cc := range lw.Result().Cookies() {
		if cc.Name == authCookieName {
			authCookie = cc
		}
	}
	if authCookie == nil {
		t.Fatal("login failed")
	}
	// 不存在 ID：404 且不发查询
	w, _ = doReq("/api/monitors/missing/check", authCookie)
	if w.Code != http.StatusNotFound || calls.Load() != 0 {
		t.Fatalf("missing monitor refresh = %d calls=%d", w.Code, calls.Load())
	}
	// 停用项：200 返回 disabled 且不发查询
	w, _ = doReq("/api/monitors/"+mons[3].ID+"/check", authCookie)
	if w.Code != http.StatusOK || calls.Load() != 0 {
		t.Fatalf("disabled monitor refresh = %d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
	}
	// 正常刷新：同步返回最新状态并可在 /api/status 读回
	w, _ = doReq("/api/monitors/"+mons[0].ID+"/check", authCookie)
	if w.Code != http.StatusOK || calls.Load() != 1 {
		t.Fatalf("single refresh = %d calls=%d body=%s", w.Code, calls.Load(), w.Body.String())
	}
	var resp struct {
		Monitor MonitorStatus `json:"monitor"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Monitor.Status != StatusDelay || resp.Monitor.CheckedAt == "" {
		t.Fatalf("unexpected refreshed status: %+v", resp.Monitor)
	}
	gr := httptest.NewRequest("GET", "/api/status", nil)
	gw := httptest.NewRecorder()
	srv.ServeHTTP(gw, gr)
	var stBody struct {
		Monitors []MonitorStatus `json:"monitors"`
	}
	_ = json.Unmarshal(gw.Body.Bytes(), &stBody)
	found := false
	for _, m := range stBody.Monitors {
		if m.ID == mons[0].ID && m.Status == StatusDelay {
			found = true
		}
	}
	if !found {
		t.Fatal("refreshed status not reflected in GET /api/status")
	}
}
