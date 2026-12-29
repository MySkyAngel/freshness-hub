package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed web
var webFS embed.FS

type Server struct {
	store   *Store
	checker *Checker
	startAt time.Time
}

func NewServer(store *Store, checker *Checker) *Server {
	return &Server{store: store, checker: checker, startAt: time.Now()}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 静态页面
	sub, err := fs.Sub(webFS, "web")
	if err == nil {
		static := http.FileServer(http.FS(sub))
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || r.URL.Path == "/index.html" {
				data, _ := fs.ReadFile(sub, "index.html")
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = w.Write(data)
				return
			}
			// 防止目录穿越
			clean := path.Clean(r.URL.Path)
			if strings.Contains(clean, "..") {
				http.NotFound(w, r)
				return
			}
			if ct := mime.TypeByExtension(path.Ext(clean)); ct != "" {
				w.Header().Set("Content-Type", ct)
			}
			w.Header().Set("Cache-Control", "no-store")
			static.ServeHTTP(w, r)
		})
	}

	// 状态
	mux.HandleFunc("GET /api/status", s.handleStatus)
	mux.HandleFunc("POST /api/check", s.handleCheck)

	// 连接
	mux.HandleFunc("GET /api/connections", s.handleListConnections)
	mux.HandleFunc("POST /api/connections", s.handleSaveConnection)
	mux.HandleFunc("POST /api/connections/test", s.handleTestConnection)
	mux.HandleFunc("DELETE /api/connections/{id}", s.handleDeleteConnection)
	mux.HandleFunc("GET /api/connections/{id}/tables", s.handleListTables)
	mux.HandleFunc("GET /api/connections/{id}/columns", s.handleListColumns)

	// 监控项
	mux.HandleFunc("GET /api/monitors", s.handleListMonitors)
	mux.HandleFunc("POST /api/monitors", s.handleAddMonitor)
	mux.HandleFunc("POST /api/monitors/batch-group", s.handleBatchMonitorGroup)
	mux.HandleFunc("POST /api/monitors/{id}/check", s.handleCheckMonitor)
	mux.HandleFunc("PUT /api/monitors/{id}", s.handleUpdateMonitor)
	mux.HandleFunc("DELETE /api/monitors/{id}", s.handleDeleteMonitor)

	// 自定义分组
	mux.HandleFunc("GET /api/groups", s.handleListGroups)
	mux.HandleFunc("POST /api/groups", s.handleAddGroup)
	mux.HandleFunc("PUT /api/groups/{name}", s.handleRenameGroup)
	mux.HandleFunc("DELETE /api/groups/{name}", s.handleDeleteGroup)

	// 设置
	mux.HandleFunc("GET /api/settings", s.handleGetSettings)
	mux.HandleFunc("PUT /api/settings", s.handleUpdateSettings)

	// 告警推送
	mux.HandleFunc("POST /api/alerts/test", s.handleTestAlert)

	// 访问口令
	mux.HandleFunc("GET /api/auth", s.handleAuth)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/logout", s.handleLogout)

	return s.authMiddleware(mux)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"error": err.Error()})
}

func decodeBody(r *http.Request, v any) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("请求格式错误: %w", err)
	}
	return nil
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	list, last := s.checker.Snapshot()
	now := time.Now()
	summary := map[string]int{
		StatusNormal: 0, StatusDelay: 0, StatusTimeout: 0,
		StatusNoData: 0, StatusError: 0, "disabled": 0, "pending": 0,
	}
	for _, m := range list {
		summary[m.Status]++
	}
	lastStr := ""
	if !last.IsZero() {
		lastStr = last.Format("2006-01-02 15:04:05")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"serverTime":  now.Format(time.RFC3339Nano),
		"intervalSec": s.store.Settings().IntervalSec,
		"lastCheckAt": lastStr,
		"summary":     summary,
		"groups":      s.store.Groups(),
		"monitors":    list,
	})
}

func (s *Server) handleCheck(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	s.checker.CheckAll(ctx)
	list, last := s.checker.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{
		"serverTime":  time.Now().Format(time.RFC3339Nano),
		"lastCheckAt": last.Format("2006-01-02 15:04:05"),
		"monitors":    list,
	})
}

// handleCheckMonitor 卡片上的「单独刷新」：同步查完这一项立即返回最新卡片状态
func (s *Server) handleCheckMonitor(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	st, err := s.checker.CheckOne(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, ErrMonitorNotFound) {
			writeErr(w, http.StatusNotFound, err)
			return
		}
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"monitor":    st,
		"serverTime": time.Now().Format(time.RFC3339Nano),
	})
}

func sanitizeConnections(in []Connection) []Connection {
	out := make([]Connection, len(in))
	copy(out, in)
	for i := range out {
		out[i].PasswordEnc = ""
	}
	return out
}

func (s *Server) handleListConnections(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{"connections": sanitizeConnections(cfg.Connections)})
}

type connectionInput struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Database    string `json:"database"`
	Username    string `json:"username"`
	Password    string `json:"password"`
	MaxConns    int    `json:"maxConns"`
	MaxIdle     int    `json:"maxIdle"`
	ConnLifeSec int    `json:"connLifeSec"`
	ConnIdleSec int    `json:"connIdleSec"`
}

func (s *Server) handleSaveConnection(w http.ResponseWriter, r *http.Request) {
	var in connectionInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	pwProvided := in.Password != ""
	if in.ID == "" && !pwProvided {
		writeErr(w, 400, errors.New("密码不能为空"))
		return
	}
	if in.Type == "" {
		in.Type = DBTypeMySQL
	}
	c, err := s.store.UpsertConnection(Connection{
		ID: in.ID, Name: in.Name, Type: in.Type, Host: in.Host, Port: in.Port,
		Database: in.Database, Username: in.Username,
		MaxConns: in.MaxConns, MaxIdle: in.MaxIdle, ConnLifeSec: in.ConnLifeSec, ConnIdleSec: in.ConnIdleSec,
	}, in.Password, pwProvided)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	c.PasswordEnc = ""
	writeJSON(w, http.StatusOK, map[string]any{"connection": c})
}

func (s *Server) handleTestConnection(w http.ResponseWriter, r *http.Request) {
	var in connectionInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	sec := ConnWithSecret{
		Connection: Connection{Type: in.Type, Host: in.Host, Port: in.Port, Database: in.Database, Username: in.Username,
			MaxConns: in.MaxConns, MaxIdle: in.MaxIdle, ConnLifeSec: in.ConnLifeSec, ConnIdleSec: in.ConnIdleSec},
		Password: in.Password,
	}
	if sec.Type == "" {
		sec.Type = DBTypeMySQL
	}
	if sec.Port <= 0 {
		sec.Port = defaultPort(sec.Type)
	}
	if in.Password == "" && in.ID != "" {
		if saved, ok := s.store.GetConnection(in.ID); ok {
			sec.Password = saved.Password
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if err := pingDB(ctx, sec); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "连接成功"})
}

func (s *Server) handleDeleteConnection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteConnection(id); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListTables(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, ok := s.store.GetConnection(id)
	if !ok {
		writeErr(w, 404, errors.New("连接不存在"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout+5*time.Second)
	defer cancel()
	tables, err := listTables(ctx, conn)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if q != "" {
		filtered := make([]TableRef, 0, len(tables))
		for _, t := range tables {
			full := t.Table
			if t.Schema != "" {
				full = t.Schema + "." + t.Table
			}
			if strings.Contains(strings.ToLower(full), q) {
				filtered = append(filtered, t)
			}
		}
		tables = filtered
	}
	if tables == nil {
		tables = []TableRef{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tables": tables})
}

func (s *Server) handleListColumns(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	conn, ok := s.store.GetConnection(id)
	if !ok {
		writeErr(w, 404, errors.New("连接不存在"))
		return
	}
	schema := r.URL.Query().Get("schema")
	table := r.URL.Query().Get("table")
	if table == "" {
		writeErr(w, 400, errors.New("缺少表名"))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout+5*time.Second)
	defer cancel()
	cols, err := listTimeColumns(ctx, conn, schema, table)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	if cols == nil {
		cols = []ColumnRef{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"columns": cols})
}

func (s *Server) handleListMonitors(w http.ResponseWriter, r *http.Request) {
	cfg := s.store.Snapshot()
	writeJSON(w, http.StatusOK, map[string]any{"monitors": cfg.Monitors})
}

type monitorInput struct {
	ConnectionID   string  `json:"connectionId"`
	Schema         string  `json:"schema"`
	Table          string  `json:"table"`
	Column         string  `json:"column"`
	Label          string  `json:"label"`
	Group          *string `json:"group"` // nil 表示不修改，空字符串表示移出分组
	WarnMinutes    int     `json:"warnMinutes"`
	TimeoutMinutes int     `json:"timeoutMinutes"`
	Enabled        *bool   `json:"enabled"`
}

func (s *Server) handleAddMonitor(w http.ResponseWriter, r *http.Request) {
	var in monitorInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	group := ""
	if in.Group != nil {
		group = *in.Group
	}
	m, err := s.store.AddMonitor(Monitor{
		ConnectionID: in.ConnectionID, Schema: in.Schema, Table: in.Table, Column: in.Column,
		Label: in.Label, Group: group, WarnMinutes: in.WarnMinutes, TimeoutMinutes: in.TimeoutMinutes, Enabled: enabled,
	})
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.checker.TriggerAsync(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"monitor": m, "groups": s.store.Groups()})
}

func (s *Server) handleUpdateMonitor(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in monitorInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	m, err := s.store.UpdateMonitor(id, func(m *Monitor) error {
		if in.Label != "" {
			m.Label = trimSpace(in.Label)
		}
		if in.Group != nil {
			m.Group = trimSpace(*in.Group)
		}
		if in.WarnMinutes > 0 {
			m.WarnMinutes = in.WarnMinutes
		}
		if in.TimeoutMinutes > 0 {
			m.TimeoutMinutes = in.TimeoutMinutes
		}
		if in.Enabled != nil {
			m.Enabled = *in.Enabled
		}
		return nil
	})
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	s.checker.TriggerAsync(context.Background())
	writeJSON(w, http.StatusOK, map[string]any{"monitor": m, "groups": s.store.Groups()})
}

func (s *Server) handleDeleteMonitor(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.store.DeleteMonitor(id); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": s.store.Groups()})
}

/* ---------- 自定义分组 ---------- */

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"groups": s.store.Groups()})
}

func (s *Server) handleAddGroup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	groups, err := s.store.AddGroup(in.Name)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": groups})
}

func (s *Server) handleRenameGroup(w http.ResponseWriter, r *http.Request) {
	oldName := r.PathValue("name")
	var in struct {
		Name string `json:"name"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	groups, err := s.store.RenameGroup(oldName, in.Name)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": groups})
}

func (s *Server) handleDeleteGroup(w http.ResponseWriter, r *http.Request) {
	groups, err := s.store.DeleteGroup(r.PathValue("name"))
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "groups": groups})
}

func (s *Server) handleBatchMonitorGroup(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs   []string `json:"ids"`
		Group string   `json:"group"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if len(in.IDs) == 0 {
		writeErr(w, 400, errors.New("请先选择要设置的监控项"))
		return
	}
	n, groups, err := s.store.BatchSetMonitorGroup(in.IDs, in.Group)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "updated": n, "groups": groups})
}

// settingsView 返回给前端的设置（不暴露口令哈希）
func (s *Server) settingsView() map[string]any {
	st := s.store.Settings()
	return map[string]any{
		"intervalSec":      st.IntervalSec,
		"queryTimeoutSec":  st.QueryTimeoutSec,
		"listen":           st.Listen,
		"passwordRequired": st.PasswordHash != "",
		"alert":            s.store.AlertPublic(),
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.settingsView())
}

type alertInput struct {
	Enabled           *bool  `json:"enabled"`
	WeComKey          string `json:"wecomKey"`
	ClearWeComKey     bool   `json:"clearWeComKey"`
	SMTPHost          string `json:"smtpHost"`
	SMTPPort          int    `json:"smtpPort"`
	SMTPUser          string `json:"smtpUser"`
	SMTPPassword      string `json:"smtpPassword"`
	ClearSMTPPassword bool   `json:"clearSmtpPassword"`
	SMTPFrom          string `json:"smtpFrom"`
	SMTPTo            string `json:"smtpTo"`
	SMTPInsecure      *bool  `json:"smtpInsecureSkipVerify"`
	NotifyDelay       *bool  `json:"notifyDelay"`
	NotifyTimeout     *bool  `json:"notifyTimeout"`
	NotifyNoData      *bool  `json:"notifyNoData"`
	NotifyError       *bool  `json:"notifyError"`
	NotifyRecovery    *bool  `json:"notifyRecovery"`
	RepeatMinutes     *int   `json:"repeatMinutes"`
}

type settingsInput struct {
	IntervalSec     int         `json:"intervalSec"`
	QueryTimeoutSec int         `json:"queryTimeoutSec"`
	Listen          string      `json:"listen"`
	Password        string      `json:"password"`
	ClearPassword   bool        `json:"clearPassword"`
	Alert           *alertInput `json:"alert"`
}

func (s *Server) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var in settingsInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if err := s.store.UpdateSettings(in.IntervalSec, in.QueryTimeoutSec, in.Listen, in.Password, in.ClearPassword); err != nil {
		writeErr(w, 400, err)
		return
	}
	if a := in.Alert; a != nil {
		up := AlertUpdate{
			Enabled:           a.Enabled,
			WeComKey:          a.WeComKey,
			ClearWeComKey:     a.ClearWeComKey,
			SMTPHost:          &a.SMTPHost,
			SMTPPort:          &a.SMTPPort,
			SMTPUser:          &a.SMTPUser,
			SMTPPassword:      a.SMTPPassword,
			ClearSMTPPassword: a.ClearSMTPPassword,
			SMTPFrom:          &a.SMTPFrom,
			SMTPTo:            &a.SMTPTo,
			SMTPInsecure:      a.SMTPInsecure,
			NotifyDelay:       a.NotifyDelay,
			NotifyTimeout:     a.NotifyTimeout,
			NotifyNoData:      a.NotifyNoData,
			NotifyError:       a.NotifyError,
			NotifyRecover:     a.NotifyRecovery,
			RepeatMinutes:     a.RepeatMinutes,
		}
		if err := s.store.UpdateAlert(up); err != nil {
			writeErr(w, 400, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, s.settingsView())
}

func (s *Server) handleTestAlert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Channel string `json:"channel"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if in.Channel == "" {
		in.Channel = "all"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := s.checker.alerter.SendTest(ctx, in.Channel); err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "测试消息已发送，请查收"})
}

const authCookieName = "fh_auth"

type loginInput struct {
	Password string `json:"password"`
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.store.PasswordRequired() {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var in loginInput
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, err)
		return
	}
	if !s.store.CheckPassword(in.Password) {
		writeErr(w, http.StatusUnauthorized, errors.New("访问口令错误"))
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    s.store.SessionToken(),
		Path:     "/",
		MaxAge:   30 * 24 * 3600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     authCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	required := s.store.PasswordRequired()
	authed := !required
	if !authed {
		if c, err := r.Cookie(authCookieName); err == nil && s.store.CheckSessionToken(c.Value) {
			authed = true
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"required": required, "authed": authed})
}

// authMiddleware 启用访问口令后：看板查看（静态页面 + GET /api/status）无需口令；其余配置类 /api/* 必须携带登录 Cookie
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.store.PasswordRequired() {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		if p == "/api/login" || p == "/api/logout" || p == "/api/auth" {
			next.ServeHTTP(w, r)
			return
		}
		if p == "/api/status" && r.Method == http.MethodGet {
			next.ServeHTTP(w, r)
			return
		}
		if c, err := r.Cookie(authCookieName); err == nil && s.store.CheckSessionToken(c.Value) {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(p, "/api/") {
			writeErr(w, http.StatusUnauthorized, errors.New("需要访问口令"))
			return
		}
		next.ServeHTTP(w, r)
	})
}
