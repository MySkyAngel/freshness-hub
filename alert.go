package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// alertState 单个监控项的上次状态与上次推送情况（内存态，重启后重新评估）
type alertState struct {
	status   string
	alerted  bool
	lastSent time.Time
}

// Alerter 根据检测结果的状态变化推送告警（企业微信机器人 / 邮件）
type Alerter struct {
	store *Store

	mu    sync.Mutex
	state map[string]alertState
}

func NewAlerter(store *Store) *Alerter {
	return &Alerter{store: store, state: map[string]alertState{}}
}

func isBadStatus(s string) bool {
	switch s {
	case StatusDelay, StatusTimeout, StatusNoData, StatusError:
		return true
	}
	return false
}

func statusTextCN(s string) string {
	switch s {
	case StatusNormal:
		return "正常"
	case StatusDelay:
		return "延迟"
	case StatusTimeout:
		return "超时"
	case StatusNoData:
		return "无数据"
	case StatusError:
		return "出错"
	case "disabled":
		return "已停用"
	}
	return s
}

// fmtAgeCN 把秒数格式化为「X 天 X 小时 X 分」形式
func fmtAgeCN(sec int64) string {
	if sec < 0 {
		sec = 0
	}
	d := sec / 86400
	h := (sec % 86400) / 3600
	m := (sec % 3600) / 60
	s := sec % 60
	switch {
	case d > 0:
		return fmt.Sprintf("%d 天 %d 小时 %d 分", d, h, m)
	case h > 0:
		return fmt.Sprintf("%d 小时 %d 分", h, m)
	case m > 0:
		return fmt.Sprintf("%d 分 %d 秒", m, s)
	}
	return fmt.Sprintf("%d 秒", s)
}

func parseMailAddrs(s string) []string {
	s = strings.NewReplacer("，", ",", "；", ",", ";", ",", "\n", ",", " ", ",").Replace(s)
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = trimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func smtpReady(a AlertSettings) bool {
	return trimSpace(a.SMTPHost) != "" && len(parseMailAddrs(a.SMTPTo)) > 0 && (trimSpace(a.SMTPFrom) != "" || trimSpace(a.SMTPUser) != "")
}

// Process 在一轮检测结束后调用：对比上次状态，决定是否推送（首次发现异常、状态升级、持续异常重复提醒、恢复正常）
func (a *Alerter) Process(list []MonitorStatus) {
	as := a.store.Settings().Alert
	as.Normalize()
	wecomKey, smtpPass := a.store.AlertSecrets()
	hasWeCom := wecomKey != ""
	hasMail := smtpReady(as)
	hasChannel := hasWeCom || hasMail

	sorted := make([]MonitorStatus, 0, len(list))
	alive := make(map[string]bool, len(list))
	for _, st := range list {
		if !st.Enabled {
			continue
		}
		sorted = append(sorted, st)
		alive[st.ID] = true
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Label < sorted[j].Label })

	type item struct {
		st   MonitorStatus
		kind string // alert / remind / recover / ""
	}
	var items []item
	now := time.Now()

	a.mu.Lock()
	for id := range a.state {
		if !alive[id] {
			delete(a.state, id)
		}
	}
	for _, st := range sorted {
		prev := a.state[st.ID]
		kind := ""
		if isBadStatus(st.Status) {
			want := false
			switch st.Status {
			case StatusDelay:
				want = as.NotifyDelay
			case StatusTimeout:
				want = as.NotifyTimeout
			case StatusNoData:
				want = as.NotifyNoData
			case StatusError:
				want = as.NotifyError
			}
			if want && as.Enabled && hasChannel {
				if prev.status != st.Status || !prev.alerted {
					kind = "alert"
				} else if as.RepeatMinutes > 0 && !prev.lastSent.IsZero() &&
					now.Sub(prev.lastSent) >= time.Duration(as.RepeatMinutes)*time.Minute {
					kind = "remind"
				}
			}
		} else if st.Status == StatusNormal && prev.alerted && as.Enabled && hasChannel && as.NotifyRecover {
			kind = "recover"
		}
		items = append(items, item{st: st, kind: kind})
	}
	a.mu.Unlock()

	var alerts, reminds, recovers []MonitorStatus
	for _, it := range items {
		switch it.kind {
		case "alert":
			alerts = append(alerts, it.st)
		case "remind":
			reminds = append(reminds, it.st)
		case "recover":
			recovers = append(recovers, it.st)
		}
	}

	sentOK := false
	if len(alerts)+len(reminds)+len(recovers) > 0 {
		subject, markdown, text := buildAlertMessage(now, alerts, reminds, recovers)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		sent, errs := dispatch(ctx, as, wecomKey, smtpPass, subject, markdown, text)
		cancel()
		for _, e := range errs {
			log.Printf("[alert] 推送失败: %v", e)
		}
		if sent > 0 {
			sentOK = true
			log.Printf("[alert] 已推送告警：异常 %d 项，持续 %d 项，恢复 %d 项（成功通道 %d 个）", len(alerts), len(reminds), len(recovers), sent)
		} else {
			log.Printf("[alert] 本轮告警未能推送（无可用通道或全部失败），下轮检测将重试")
		}
	}

	// 更新状态记忆
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, it := range items {
		prev := a.state[it.st.ID]
		next := prev
		next.status = it.st.Status
		if it.st.Status == StatusNormal {
			if it.kind == "recover" && !sentOK {
				// 恢复通知没发出去：保留 alerted，下轮检测重试
			} else {
				next.alerted = false
				next.lastSent = time.Time{}
			}
		} else if it.kind != "" && sentOK {
			next.alerted = true
			next.lastSent = now
		}
		a.state[it.st.ID] = next
	}
}

func buildItemLine(st MonitorStatus) (line string, wemail string) {
	var detail []string
	if st.Status == StatusNoData {
		detail = append(detail, "表里没有查到数据")
	} else if st.Status == StatusError {
		if st.Error != "" {
			detail = append(detail, "错误："+st.Error)
		}
	} else {
		if st.Latest != "" {
			detail = append(detail, "最新数据："+st.Latest)
		}
		if st.AgeSeconds != nil {
			detail = append(detail, "距今："+fmtAgeCN(*st.AgeSeconds))
		}
		detail = append(detail, fmt.Sprintf("阈值：延迟 %d 分钟 / 超时 %d 分钟", st.WarnMinutes, st.TimeoutMinutes))
	}
	conn := ""
	if st.ConnectionName != "" {
		conn = "（" + st.ConnectionName + "）"
	}
	return fmt.Sprintf("%s %s%s", statusTextCN(st.Status), st.Label, conn),
		fmt.Sprintf("[%s] %s%s\n    %s", statusTextCN(st.Status), st.Label, conn, strings.Join(detail, "；"))
}

func buildAlertMessage(now time.Time, alerts, reminds, recovers []MonitorStatus) (subject, markdown, text string) {
	ts := now.Format("2006-01-02 15:04:05")
	countBad := func(list []MonitorStatus) map[string]int {
		m := map[string]int{}
		for _, s := range list {
			m[s.Status]++
		}
		return m
	}
	badCounts := countBad(alerts)
	for _, s := range reminds {
		badCounts[s.Status]++
	}
	summaryParts := []string{}
	for _, k := range []string{StatusTimeout, StatusError, StatusDelay, StatusNoData} {
		if badCounts[k] > 0 {
			summaryParts = append(summaryParts, fmt.Sprintf("%s %d 项", statusTextCN(k), badCounts[k]))
		}
	}
	title := "数据新鲜度告警"
	if len(alerts)+len(reminds) == 0 && len(recovers) > 0 {
		title = "数据新鲜度恢复通知"
		subject = fmt.Sprintf("【%s】%d 项已恢复正常 %s", title, len(recovers), ts)
	} else if len(summaryParts) > 0 {
		subject = fmt.Sprintf("【%s】%s %s", title, strings.Join(summaryParts, "、"), ts)
	} else {
		subject = fmt.Sprintf("【%s】%s", title, ts)
	}

	var md, tx strings.Builder
	fmt.Fprintf(&md, "### %s\n> %s\n", title, ts)
	fmt.Fprintf(&tx, "%s\n时间：%s\n\n", title, ts)

	writeGroup := func(mdTitle, txTitle string, list []MonitorStatus, style string) {
		if len(list) == 0 {
			return
		}
		fmt.Fprintf(&md, "\n**%s（%d 项）**\n", mdTitle, len(list))
		fmt.Fprintf(&tx, "■ %s（%d 项）\n", txTitle, len(list))
		for _, st := range list {
			line, long := buildItemLine(st)
			if style == "" {
				fmt.Fprintf(&md, "- %s\n", line)
			} else {
				fmt.Fprintf(&md, "- <font color=\"%s\">%s</font>\n", style, line)
			}
			tx.WriteString(long + "\n")
		}
		tx.WriteString("\n")
	}
	writeGroup("新发现异常", "新发现异常", alerts, "warning")
	writeGroup("持续异常提醒", "持续异常提醒", reminds, "warning")
	writeGroup("已恢复正常", "已恢复正常", recovers, "info")

	fmt.Fprintf(&md, "\n<font color=\"comment\">来自数据新鲜度工作台 · %s</font>", ts)
	fmt.Fprintf(&tx, "--\n来自数据新鲜度工作台 · %s\n", ts)
	return subject, md.String(), tx.String()
}

// dispatch 向已配置的通道发送；返回成功通道数与各通道错误
func dispatch(ctx context.Context, as AlertSettings, wecomKey, smtpPass, subject, markdown, text string) (sent int, errs []string) {
	if wecomKey != "" {
		if err := sendWeCom(ctx, wecomKey, markdown); err != nil {
			errs = append(errs, "企业微信: "+err.Error())
		} else {
			sent++
		}
	}
	if smtpReady(as) {
		if err := sendMail(ctx, as, smtpPass, subject, text); err != nil {
			errs = append(errs, "邮件: "+err.Error())
		} else {
			sent++
		}
	}
	return sent, errs
}

// SendTest 发送测试消息；channel 取 wecom / email / all
func (a *Alerter) SendTest(ctx context.Context, channel string) error {
	as := a.store.Settings().Alert
	as.Normalize()
	wecomKey, smtpPass := a.store.AlertSecrets()
	ts := time.Now().Format("2006-01-02 15:04:05")
	markdown := fmt.Sprintf("### 数据新鲜度工作台\n> 测试消息 · %s\n<font color=\"info\">告警推送配置正常</font>，收到这条消息说明通道可用。", ts)
	subject := "【数据新鲜度工作台】测试消息"
	text := "这是一条测试消息，收到它说明告警推送配置正常。\n发送时间：" + ts + "\n"

	var errs []string
	did := false
	if channel == "wecom" || channel == "all" {
		if wecomKey == "" {
			errs = append(errs, "尚未配置企业微信机器人 Webhook Key")
		} else {
			did = true
			if err := sendWeCom(ctx, wecomKey, markdown); err != nil {
				errs = append(errs, "企业微信: "+err.Error())
			}
		}
	}
	if channel == "email" || channel == "all" {
		if !smtpReady(as) {
			errs = append(errs, "SMTP 配置不完整（需填写服务器、发件人/账号、收件人）")
		} else {
			did = true
			if err := sendMail(ctx, as, smtpPass, subject, text); err != nil {
				errs = append(errs, "邮件: "+err.Error())
			}
		}
	}
	if !did && len(errs) == 0 {
		return errors.New("未知的测试通道")
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "；"))
	}
	return nil
}

// wecomWebhookBase 企业微信机器人 Webhook 地址前缀（单元测试时可替换为本地模拟服务）
var wecomWebhookBase = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key="

// sendWeCom 企业微信群机器人 Webhook（markdown 消息）
func sendWeCom(ctx context.Context, key, markdown string) error {
	if len(markdown) > 3900 {
		markdown = truncateUTF8(markdown, 3900)
	}
	u := wecomWebhookBase + url.QueryEscape(key)
	payload, _ := json.Marshal(map[string]any{
		"msgtype":  "markdown",
		"markdown": map[string]string{"content": markdown},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("请求企业微信失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("企业微信返回 HTTP %d", resp.StatusCode)
	}
	var out struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return fmt.Errorf("企业微信响应解析失败")
	}
	if out.ErrCode != 0 {
		return fmt.Errorf("企业微信返回错误(%d): %s", out.ErrCode, out.ErrMsg)
	}
	return nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func addrOf(s string) string {
	if a, err := mail.ParseAddress(s); err == nil {
		return a.Address
	}
	return trimSpace(s)
}

// sendMail 通过 SMTP 发送纯文本邮件：465 用隐式 TLS，其他端口支持 STARTTLS
func sendMail(ctx context.Context, a AlertSettings, pass, subject, body string) error {
	host := trimSpace(a.SMTPHost)
	port := a.SMTPPort
	if port <= 0 {
		port = 465
	}
	from := trimSpace(a.SMTPFrom)
	if from == "" {
		from = trimSpace(a.SMTPUser)
	}
	fromAddr := addrOf(from)
	rcpts := parseMailAddrs(a.SMTPTo)
	if host == "" || fromAddr == "" || len(rcpts) == 0 {
		return errors.New("SMTP 配置不完整（服务器、发件人、收件人不能为空）")
	}
	for _, rc := range rcpts {
		ra := addrOf(rc)
		if !strings.Contains(ra, "@") {
			return fmt.Errorf("收件人地址格式不正确: %s", rc)
		}
	}
	if !strings.Contains(fromAddr, "@") {
		return fmt.Errorf("发件人地址格式不正确: %s", from)
	}

	tlsCfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: a.SMTPInsecure}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: 12 * time.Second}
	var conn net.Conn
	var err error
	if port == 465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, tlsCfg)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return fmt.Errorf("连接 SMTP 服务器 %s 失败: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("SMTP 握手失败: %w", err)
	}
	defer c.Close()

	if port != 465 {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return fmt.Errorf("STARTTLS 失败: %w", err)
			}
		}
	}
	if trimSpace(a.SMTPUser) != "" {
		if err := c.Auth(smtp.PlainAuth("", trimSpace(a.SMTPUser), pass, host)); err != nil {
			return fmt.Errorf("SMTP 认证失败: %w", err)
		}
	}
	if err := c.Mail(fromAddr); err != nil {
		return fmt.Errorf("MAIL FROM 被拒绝: %w", err)
	}
	for _, rc := range rcpts {
		if err := c.Rcpt(addrOf(rc)); err != nil {
			return fmt.Errorf("RCPT TO(%s) 被拒绝: %w", rc, err)
		}
	}
	wc, err := c.Data()
	if err != nil {
		return fmt.Errorf("DATA 失败: %w", err)
	}
	msg := buildMIMEText(from, strings.Join(rcpts, ", "), subject, body)
	if _, err := wc.Write([]byte(msg)); err != nil {
		return fmt.Errorf("写入邮件内容失败: %w", err)
	}
	if err := wc.Close(); err != nil {
		return fmt.Errorf("提交邮件失败: %w", err)
	}
	_ = c.Quit()
	return nil
}

func buildMIMEText(from, to, subject, body string) string {
	var b strings.Builder
	b.WriteString("From: " + from + "\n")
	b.WriteString("To: " + to + "\n")
	b.WriteString("Subject: =?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte(subject)) + "?=\n")
	b.WriteString("Date: " + time.Now().Format(time.RFC1123Z) + "\n")
	b.WriteString("MIME-Version: 1.0\n")
	b.WriteString("Content-Type: text/plain; charset=UTF-8\n")
	b.WriteString("Content-Transfer-Encoding: base64\n")
	b.WriteString("\n")
	enc := base64.StdEncoding.EncodeToString([]byte(body))
	for len(enc) > 76 {
		b.WriteString(enc[:76] + "\n")
		enc = enc[76:]
	}
	b.WriteString(enc + "\n")
	return b.String()
}