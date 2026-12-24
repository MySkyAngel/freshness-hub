package main

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

/* ---------- 本地假 SMTP 服务器 ---------- */

type fakeSMTP struct {
	ln   net.Listener
	mu   sync.Mutex
	msgs []string
	auth []string
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &fakeSMTP{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := func(s string) { fmt.Fprintf(c, "%s\r\n", s) }
	w("220 fake ESMTP")
	inData := false
	var data strings.Builder
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		s := strings.TrimRight(line, "\r\n")
		if inData {
			if s == "." {
				inData = false
				f.mu.Lock()
				f.msgs = append(f.msgs, data.String())
				f.mu.Unlock()
				data.Reset()
				w("250 OK")
			} else {
				data.WriteString(s + "\n")
			}
			continue
		}
		up := strings.ToUpper(s)
		switch {
		case strings.HasPrefix(up, "EHLO"), strings.HasPrefix(up, "HELO"):
			w("250-fake")
			w("250 AUTH PLAIN")
		case strings.HasPrefix(up, "AUTH PLAIN"):
			parts := strings.Fields(s)
			if len(parts) >= 3 {
				if b, err := base64.StdEncoding.DecodeString(parts[2]); err == nil {
					f.mu.Lock()
					f.auth = append(f.auth, string(b))
					f.mu.Unlock()
				}
			}
			w("235 OK")
		case up == "DATA":
			inData = true
			w("354 End data with <CR><LF>.<CR><LF>")
		case up == "QUIT":
			w("221 Bye")
			return
		default:
			w("250 OK")
		}
	}
}

func (f *fakeSMTP) messages() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.msgs...)
}

func (f *fakeSMTP) auths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auth...)
}

func (f *fakeSMTP) port() int {
	return f.ln.Addr().(*net.TCPAddr).Port
}

func decodeMailBody(raw string) string {
	i := strings.Index(raw, "\n\n")
	if i < 0 {
		return raw
	}
	body := raw[i+2:]
	var b strings.Builder
	for _, line := range strings.Split(body, "\n") {
		s, err := base64.StdEncoding.DecodeString(strings.TrimSpace(line))
		if err == nil {
			b.Write(s)
		}
	}
	return b.String()
}

func decodeSubject(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "Subject: ") {
			s := strings.TrimSpace(strings.TrimPrefix(line, "Subject: "))
			s = strings.TrimPrefix(s, "=?UTF-8?B?")
			s = strings.TrimSuffix(s, "?=")
			if b, err := base64.StdEncoding.DecodeString(s); err == nil {
				return string(b)
			}
			return s
		}
	}
	return ""
}

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }
func strPtr(s string) *string {
	return &s
}

func mstatus(id, label, status string, age int64) MonitorStatus {
	a := age
	return MonitorStatus{
		ID: id, Label: label, Enabled: true, Status: status, Table: label, Column: "date",
		WarnMinutes: 60, TimeoutMinutes: 120, AgeSeconds: &a, Latest: "2026-12-24 08:00:00",
		ConnectionName: "测试库",
	}
}

func newAlertTestStore(t *testing.T, smtpPort int) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	err = store.UpdateAlert(AlertUpdate{
		Enabled:       boolPtr(true),
		SMTPHost:      strPtr("127.0.0.1"),
		SMTPPort:      intPtr(smtpPort),
		SMTPUser:      strPtr("alert@example.com"),
		SMTPPassword:  "smtp-secret",
		SMTPFrom:      strPtr("FreshnessHub <alert@example.com>"),
		SMTPTo:        strPtr("ops@example.com, ops2@example.com"),
		NotifyDelay:   boolPtr(true),
		NotifyTimeout: boolPtr(true),
		NotifyNoData:  boolPtr(true),
		NotifyError:   boolPtr(true),
		NotifyRecover: boolPtr(true),
		RepeatMinutes: intPtr(60),
	})
	if err != nil {
		t.Fatalf("UpdateAlert: %v", err)
	}
	return store
}

/* ---------- 状态变化 → 推送 的完整链路（真实走 sendMail） ---------- */

func TestAlertTransitionsEndToEnd(t *testing.T) {
	smtpSrv := startFakeSMTP(t)
	store := newAlertTestStore(t, smtpSrv.port())
	al := NewAlerter(store)
	ctx := context.Background()
	now := time.Now().Format("2006-01-02 15:04:05")

	// 1) 首次检测：一项正常、一项超时 → 推送 1 封告警
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusTimeout, 3*3600),
	})
	msgs := smtpSrv.messages()
	if len(msgs) != 1 {
		t.Fatalf("首次异常应推送 1 封邮件，实际 %d", len(msgs))
	}
	body := decodeMailBody(msgs[0])
	if !strings.Contains(body, "ymdpd21") || !strings.Contains(body, "超时") || !strings.Contains(body, "3 小时 0 分") {
		t.Fatalf("告警正文不符合预期:\n%s", body)
	}
	if strings.Contains(body, "ymdpd1") {
		t.Fatalf("正常项不应出现在告警正文:\n%s", body)
	}
	if sub := decodeSubject(msgs[0]); !strings.Contains(sub, "数据新鲜度告警") || !strings.Contains(sub, "超时 1 项") {
		t.Fatalf("邮件主题不符合预期: %s", sub)
	}
	if !strings.Contains(msgs[0], "To: ops@example.com, ops2@example.com") {
		t.Fatalf("收件人解析不符合预期:\n%s", msgs[0])
	}
	if auths := smtpSrv.auths(); len(auths) != 1 || !strings.Contains(auths[0], "smtp-secret") {
		t.Fatalf("SMTP 认证信息不符合预期: %v", auths)
	}

	// 2) 状态没变、未到重复提醒间隔 → 不重复推送
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusTimeout, 3*3600+240),
	})
	if len(smtpSrv.messages()) != 1 {
		t.Fatalf("未到间隔不应重复推送，实际 %d 封", len(smtpSrv.messages()))
	}

	// 3) 超过重复提醒间隔 → 推送「持续异常提醒」
	al.state["b"] = alertState{status: StatusTimeout, alerted: true, lastSent: time.Now().Add(-2 * time.Hour)}
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusTimeout, 5*3600),
	})
	msgs = smtpSrv.messages()
	if len(msgs) != 2 || !strings.Contains(decodeMailBody(msgs[1]), "持续异常提醒") {
		t.Fatalf("应推送持续异常提醒，实际 %d 封", len(msgs))
	}

	// 4) 延迟 → 超时（状态升级）→ 立即再推送
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusTimeout, 5*3600),
		mstatus("c", "ymdpd2", StatusDelay, 90*60),
	})
	msgs = smtpSrv.messages()
	if len(msgs) != 3 || !strings.Contains(decodeMailBody(msgs[2]), "ymdpd2") {
		t.Fatalf("新增延迟项应立即推送，实际 %d 封", len(msgs))
	}
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusTimeout, 5*3600),
		mstatus("c", "ymdpd2", StatusTimeout, 130*60),
	})
	msgs = smtpSrv.messages()
	if len(msgs) != 4 || !strings.Contains(decodeSubject(msgs[3]), "超时 1 项") || !strings.Contains(decodeMailBody(msgs[3]), "ymdpd2") {
		t.Fatalf("延迟升级为超时应立即再推送，实际 %d 封，主题=%s", len(msgs), decodeSubject(msgs[len(msgs)-1]))
	}

	// 5) 全部恢复正常 → 推送恢复通知
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusNormal, 60),
		mstatus("c", "ymdpd2", StatusNormal, 60),
	})
	msgs = smtpSrv.messages()
	if len(msgs) != 5 {
		t.Fatalf("恢复应推送 1 封，实际累计 %d 封", len(msgs))
	}
	rbody := decodeMailBody(msgs[4])
	if !strings.Contains(rbody, "已恢复正常") || !strings.Contains(rbody, "ymdpd21") || !strings.Contains(rbody, "ymdpd2") {
		t.Fatalf("恢复通知正文不符合预期:\n%s", rbody)
	}
	if sub := decodeSubject(msgs[4]); !strings.Contains(sub, "恢复") {
		t.Fatalf("恢复通知主题不符合预期: %s", sub)
	}
	// 恢复后再次正常 → 不再推送
	al.Process([]MonitorStatus{
		mstatus("a", "ymdpd1", StatusNormal, 60),
		mstatus("b", "ymdpd21", StatusNormal, 60),
	})
	if len(smtpSrv.messages()) != 5 {
		t.Fatalf("恢复后不应再推送")
	}
	_ = ctx
	_ = now

	// 6) 关闭总开关 → 不推送；重新开启后立即补推
	if err := store.UpdateAlert(AlertUpdate{Enabled: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	al.Process([]MonitorStatus{mstatus("d", "ymdpd3", StatusError, 0)})
	if len(smtpSrv.messages()) != 5 {
		t.Fatalf("关闭总开关后不应推送")
	}
	if err := store.UpdateAlert(AlertUpdate{Enabled: boolPtr(true)}); err != nil {
		t.Fatal(err)
	}
	al.Process([]MonitorStatus{mstatus("d", "ymdpd3", StatusError, 0)})
	msgs = smtpSrv.messages()
	if len(msgs) != 6 || !strings.Contains(decodeMailBody(msgs[5]), "出错") {
		t.Fatalf("重新开启后应立即补推当前异常，实际 %d 封", len(msgs))
	}
}

/* ---------- 企业微信机器人 + 测试消息 ---------- */

func TestWeComAndSendTest(t *testing.T) {
	var gotKey, gotContent, gotMsgType string
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.URL.Query().Get("key")
		var payload struct {
			MsgType  string `json:"msgtype"`
			Markdown struct {
				Content string `json:"content"`
			} `json:"markdown"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		gotMsgType = payload.MsgType
		gotContent = payload.Markdown.Content
		if fail {
			_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook url"}`))
			return
		}
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	old := wecomWebhookBase
	wecomWebhookBase = srv.URL + "/send?key="
	defer func() { wecomWebhookBase = old }()

	smtpSrv := startFakeSMTP(t)
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// 直接粘贴完整 Webhook 地址，应自动提取 key
	err = store.UpdateAlert(AlertUpdate{
		Enabled:      boolPtr(true),
		WeComKey:     "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=693a91f6-abcd-9415",
		SMTPHost:     strPtr("127.0.0.1"),
		SMTPPort:     intPtr(smtpSrv.port()),
		SMTPUser:     strPtr("alert@example.com"),
		SMTPPassword: "pw",
		SMTPFrom:     strPtr("alert@example.com"),
		SMTPTo:       strPtr("ops@example.com"),
	})
	if err != nil {
		t.Fatalf("UpdateAlert: %v", err)
	}
	view := store.AlertPublic()
	if !view.WeComConfigured || view.WeComMasked != "****9415" {
		t.Fatalf("企微 Key 掩码不符合预期: %+v", view)
	}
	// 配置文件里不能出现明文 key
	raw, _ := os.ReadFile(filepath.Join(store.DataDir(), "config.json"))
	if strings.Contains(string(raw), "693a91f6-abcd-9415") || strings.Contains(string(raw), `"pw"`) {
		t.Fatalf("config.json 泄露了明文密钥:\n%s", raw)
	}

	al := NewAlerter(store)
	// 测试消息：企业微信
	if err := al.SendTest(context.Background(), "wecom"); err != nil {
		t.Fatalf("SendTest wecom: %v", err)
	}
	if gotKey != "693a91f6-abcd-9415" || gotMsgType != "markdown" || !strings.Contains(gotContent, "测试消息") {
		t.Fatalf("企微请求不符合预期: key=%q type=%q content=%q", gotKey, gotMsgType, gotContent)
	}
	// 测试消息：邮件
	if err := al.SendTest(context.Background(), "email"); err != nil {
		t.Fatalf("SendTest email: %v", err)
	}
	if len(smtpSrv.messages()) != 1 || !strings.Contains(decodeSubject(smtpSrv.messages()[0]), "测试消息") {
		t.Fatalf("测试邮件不符合预期: %v", smtpSrv.messages())
	}
	// all 通道
	if err := al.SendTest(context.Background(), "all"); err != nil {
		t.Fatalf("SendTest all: %v", err)
	}
	if len(smtpSrv.messages()) != 2 {
		t.Fatalf("all 通道应各发一封")
	}
	// 企微返回错误 → 报错透出
	fail = true
	if err := al.SendTest(context.Background(), "wecom"); err == nil || !strings.Contains(err.Error(), "93000") {
		t.Fatalf("企微错误应透出，实际: %v", err)
	}
	// 自动告警走企微通道也应带 markdown 告警内容
	fail = false
	al.Process([]MonitorStatus{mstatus("x", "ymdpd9", StatusNoData, 0)})
	if !strings.Contains(gotContent, "无数据") || !strings.Contains(gotContent, "ymdpd9") || !strings.Contains(gotContent, "<font color=\"warning\">") {
		t.Fatalf("企微告警 markdown 不符合预期:\n%s", gotContent)
	}
	// 清空密钥
	if err := store.UpdateAlert(AlertUpdate{ClearWeComKey: true, ClearSMTPPassword: true}); err != nil {
		t.Fatal(err)
	}
	v2 := store.AlertPublic()
	if v2.WeComConfigured || v2.SMTPPassSet {
		t.Fatalf("清空后仍显示已配置: %+v", v2)
	}
	if err := al.SendTest(context.Background(), "wecom"); err == nil || !strings.Contains(err.Error(), "尚未配置") {
		t.Fatalf("未配置企微应提示，实际: %v", err)
	}
}

/* ---------- 消息拼装细节 ---------- */

func TestBuildAlertMessageMixed(t *testing.T) {
	now := time.Date(2026, 12, 24, 10, 0, 0, 0, time.Local)
	subject, md, text := buildAlertMessage(now,
		[]MonitorStatus{mstatus("a", "ymdpd21", StatusTimeout, 7200)},
		[]MonitorStatus{mstatus("b", "ymdpd5", StatusDelay, 5400)},
		[]MonitorStatus{mstatus("c", "ymdpd1", StatusNormal, 30)},
	)
	if !strings.Contains(subject, "超时 1 项") || !strings.Contains(subject, "延迟 1 项") || !strings.Contains(subject, "2026-12-24 10:00:00") {
		t.Fatalf("subject: %s", subject)
	}
	for _, want := range []string{"新发现异常（1 项）", "持续异常提醒（1 项）", "已恢复正常（1 项）", "ymdpd21", "ymdpd5", "ymdpd1"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown 缺少 %q:\n%s", want, md)
		}
		if !strings.Contains(text, want) {
			t.Fatalf("text 缺少 %q:\n%s", want, text)
		}
	}
}