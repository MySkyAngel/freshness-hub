package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DBTypeMySQL     = "mysql"
	DBTypePostgres  = "postgres"
	DBTypeSQLServer = "sqlserver"
)

// Connection 数据库连接配置（密码加密后存储）
type Connection struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Database    string `json:"database"`
	Username    string `json:"username"`
	PasswordEnc string `json:"passwordEnc,omitempty"`

	// 数据库连接池相关配置（默认每库只占 1 条连接）
	MaxConns    int `json:"maxConns"`    // 连接池上限：该数据库同时最多占用几条连接（1~8，默认 1）
	MaxIdle     int `json:"maxIdle"`     // 空闲连接数（默认与上限相同）
	ConnLifeSec int `json:"connLifeSec"` // 连接寿命（秒），默认 300
	ConnIdleSec int `json:"connIdleSec"` // 空闲回收（秒），默认 120
}

// Normalize 补全连接池配置的默认值并做范围保护（旧配置没有这些字段时按 1 条连接处理）
func (c *Connection) Normalize() {
	if c.MaxConns <= 0 {
		c.MaxConns = 1
		c.MaxIdle = 1
	}
	if c.MaxConns > 8 {
		c.MaxConns = 8
	}
	if c.MaxIdle < 0 {
		c.MaxIdle = 0
	}
	if c.MaxIdle > c.MaxConns {
		c.MaxIdle = c.MaxConns
	}
	if c.ConnLifeSec <= 0 {
		c.ConnLifeSec = 300
	}
	if c.ConnIdleSec <= 0 {
		c.ConnIdleSec = 120
	}
}

// poolParams 返回连接池实际参数
func (c Connection) poolParams() (maxOpen, maxIdle int, life, idle time.Duration) {
	cp := c
	cp.Normalize()
	return cp.MaxConns, cp.MaxIdle, time.Duration(cp.ConnLifeSec) * time.Second, time.Duration(cp.ConnIdleSec) * time.Second
}

// Monitor 一个监控项：某张表的某个时间列；Group 为自定义分组名（留空表示未分组）
type Monitor struct {
	ID             string `json:"id"`
	ConnectionID   string `json:"connectionId"`
	Schema         string `json:"schema,omitempty"`
	Table          string `json:"table"`
	Column         string `json:"column"`
	Label          string `json:"label,omitempty"`
	Group          string `json:"group,omitempty"`
	WarnMinutes    int    `json:"warnMinutes"`
	TimeoutMinutes int    `json:"timeoutMinutes"`
	Enabled        bool   `json:"enabled"`
}

// AlertSettings 告警推送配置（企业微信机器人 + SMTP 邮件）；密钥/口令加密存储
type AlertSettings struct {
	V             int    `json:"v,omitempty"` // 配置版本，用于补默认值
	Enabled       bool   `json:"enabled"`     // 告警推送总开关
	WeComKeyEnc   string `json:"wecomKeyEnc,omitempty"`
	SMTPHost      string `json:"smtpHost,omitempty"`
	SMTPPort      int    `json:"smtpPort,omitempty"`
	SMTPUser      string `json:"smtpUser,omitempty"`
	SMTPPassEnc   string `json:"smtpPassEnc,omitempty"`
	SMTPFrom      string `json:"smtpFrom,omitempty"`
	SMTPTo        string `json:"smtpTo,omitempty"`
	SMTPInsecure  bool   `json:"smtpInsecureSkipVerify,omitempty"` // 内网自签证书时跳过 TLS 校验
	NotifyDelay   bool   `json:"notifyDelay"`
	NotifyTimeout bool   `json:"notifyTimeout"`
	NotifyNoData  bool   `json:"notifyNoData"`
	NotifyError   bool   `json:"notifyError"`
	NotifyRecover bool   `json:"notifyRecovery"`
	RepeatMinutes int    `json:"repeatMinutes"` // 持续异常重复提醒间隔（分钟），0 表示只提醒一次
}

// Normalize 旧配置没有告警字段时补上默认值
func (a *AlertSettings) Normalize() {
	if a.V == 0 {
		a.V = 1
		a.NotifyDelay, a.NotifyTimeout, a.NotifyNoData, a.NotifyError, a.NotifyRecover = true, true, true, true, true
		a.RepeatMinutes = 120
	}
	if a.SMTPPort <= 0 {
		a.SMTPPort = 465
	}
	if a.RepeatMinutes < 0 {
		a.RepeatMinutes = 0
	}
	if a.RepeatMinutes > 10080 {
		a.RepeatMinutes = 10080
	}
}

// AlertView 返回给前端的告警配置（密钥/口令只给是否已配置与掩码）
type AlertView struct {
	Enabled         bool   `json:"enabled"`
	WeComConfigured bool   `json:"wecomConfigured"`
	WeComMasked     string `json:"wecomMasked"`
	SMTPHost        string `json:"smtpHost"`
	SMTPPort        int    `json:"smtpPort"`
	SMTPUser        string `json:"smtpUser"`
	SMTPPassSet     bool   `json:"smtpPasswordConfigured"`
	SMTPFrom        string `json:"smtpFrom"`
	SMTPTo          string `json:"smtpTo"`
	SMTPInsecure    bool   `json:"smtpInsecureSkipVerify"`
	NotifyDelay     bool   `json:"notifyDelay"`
	NotifyTimeout   bool   `json:"notifyTimeout"`
	NotifyNoData    bool   `json:"notifyNoData"`
	NotifyError     bool   `json:"notifyError"`
	NotifyRecover   bool   `json:"notifyRecovery"`
	RepeatMinutes   int    `json:"repeatMinutes"`
}

// AlertUpdate 告警配置的增量更新（指针为 nil 表示不修改）
type AlertUpdate struct {
	Enabled           *bool
	WeComKey          string
	ClearWeComKey     bool
	SMTPHost          *string
	SMTPPort          *int
	SMTPUser          *string
	SMTPPassword      string
	ClearSMTPPassword bool
	SMTPFrom          *string
	SMTPTo            *string
	SMTPInsecure      *bool
	NotifyDelay       *bool
	NotifyTimeout     *bool
	NotifyNoData      *bool
	NotifyError       *bool
	NotifyRecover     *bool
	RepeatMinutes     *int
}

func maskSecret(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= 4 {
		return "****"
	}
	return "****" + string(r[len(r)-4:])
}

// normalizeWeComKey 支持只填 key，也兼容直接粘贴完整 Webhook 地址
func normalizeWeComKey(s string) string {
	s = trimSpace(s)
	if i := strings.Index(s, "key="); i >= 0 {
		s = s[i+4:]
		if j := strings.IndexAny(s, "&# \t\r\n"); j >= 0 {
			s = s[:j]
		}
	}
	return trimSpace(s)
}

type Settings struct {
	IntervalSec     int           `json:"intervalSec"`
	QueryTimeoutSec int           `json:"queryTimeoutSec"`
	Listen          string        `json:"listen"`
	PasswordHash    string        `json:"passwordHash,omitempty"` // 访问口令的 HMAC，留空表示不启用口令
	Alert           AlertSettings `json:"alert"`
}

type Config struct {
	Connections []Connection `json:"connections"`
	Monitors    []Monitor    `json:"monitors"`
	Groups      []string     `json:"groups,omitempty"` // 自定义分组顺序；监控项分组不在列表时自动补入
	Settings    Settings     `json:"settings"`
}

// Store 负责配置读写与密码加解密
type Store struct {
	mu       sync.RWMutex
	dir      string
	path     string
	cfg      Config
	key      []byte
	saveErr  error
	listenCh chan struct{} // 监听地址变更通知（容量 1，非阻塞）
}

func NewStore(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}
	s := &Store{dir: dataDir, path: filepath.Join(dataDir, "config.json"), listenCh: make(chan struct{}, 1)}
	keyPath := filepath.Join(dataDir, "secret.key")
	key, err := os.ReadFile(keyPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		key = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return nil, err
		}
		if err := os.WriteFile(keyPath, key, 0o600); err != nil {
			return nil, err
		}
	} else if len(key) != 32 {
		return nil, fmt.Errorf("secret.key 长度异常")
	}
	s.key = key
	s.cfg = Config{Settings: Settings{IntervalSec: 30, QueryTimeoutSec: 30, Listen: "127.0.0.1:17080"}}
	if raw, err := os.ReadFile(s.path); err == nil {
		if err := json.Unmarshal(raw, &s.cfg); err != nil {
			return nil, fmt.Errorf("解析 config.json 失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if s.cfg.Settings.IntervalSec < 5 {
		s.cfg.Settings.IntervalSec = 30
	}
	if s.cfg.Settings.QueryTimeoutSec < 5 {
		s.cfg.Settings.QueryTimeoutSec = 30
	}
	if s.cfg.Settings.Listen == "" {
		s.cfg.Settings.Listen = "127.0.0.1:17080"
	}
	s.cfg.Settings.Alert.Normalize()
	if s.cfg.Connections == nil {
		s.cfg.Connections = []Connection{}
	}
	for i := range s.cfg.Connections {
		s.cfg.Connections[i].Normalize()
	}
	if s.cfg.Monitors == nil {
		s.cfg.Monitors = []Monitor{}
	}
	if s.cfg.Groups == nil {
		s.cfg.Groups = []string{}
	}
	// 兼容已有配置：把监控项上已经出现的分组并入分组列表
	for _, m := range s.cfg.Monitors {
		if g := trimSpace(m.Group); g != "" && !containsStr(s.cfg.Groups, g) {
			s.cfg.Groups = append(s.cfg.Groups, g)
		}
	}
	return s, nil
}

func (s *Store) DataDir() string { return s.dir }

func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *Store) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *Store) Snapshot() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := Config{
		Connections: append([]Connection(nil), s.cfg.Connections...),
		Monitors:    append([]Monitor(nil), s.cfg.Monitors...),
		Groups:      append([]string(nil), s.groupsLocked()...),
		Settings:    s.cfg.Settings,
	}
	return out
}

func (s *Store) Settings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Settings
}

func (s *Store) SetInterval(sec int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sec < 5 {
		sec = 5
	}
	s.cfg.Settings.IntervalSec = sec
	return s.saveLocked()
}

// UpdateSettingsBy 修改检测间隔与查询超时（<=0 表示不改）
func (s *Store) UpdateSettingsBy(intervalSec, queryTimeoutSec int) error {
	return s.UpdateSettings(intervalSec, queryTimeoutSec, "", "", false)
}

// UpdateSettings 更新检测设置、监听地址与访问口令
func (s *Store) UpdateSettings(intervalSec, queryTimeoutSec int, listen, password string, clearPassword bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if intervalSec > 0 {
		if intervalSec < 5 {
			intervalSec = 5
		}
		s.cfg.Settings.IntervalSec = intervalSec
	}
	if queryTimeoutSec > 0 {
		if queryTimeoutSec < 5 {
			queryTimeoutSec = 5
		}
		s.cfg.Settings.QueryTimeoutSec = queryTimeoutSec
	}
	listen = trimSpace(listen)
	listenChanged := false
	if listen != "" && listen != s.cfg.Settings.Listen {
		host, portStr, err := net.SplitHostPort(listen)
		if err != nil || strings.TrimSpace(portStr) == "" {
			return fmt.Errorf("监听地址格式应为 IP:端口，例如 127.0.0.1:17080 或 0.0.0.0:17080")
		}
		if _, err := strconv.Atoi(portStr); err != nil {
			return fmt.Errorf("监听端口必须是数字")
		}
		_ = host
		s.cfg.Settings.Listen = listen
		listenChanged = true
	}
	if clearPassword {
		s.cfg.Settings.PasswordHash = ""
	} else if password != "" {
		s.cfg.Settings.PasswordHash = s.passwordHMAC(password)
	}
	if err := s.saveLocked(); err != nil {
		return err
	}
	if listenChanged {
		select {
		case s.listenCh <- struct{}{}:
		default:
		}
	}
	return nil
}

// ListenChanged 监听地址变更信号
func (s *Store) ListenChanged() <-chan struct{} { return s.listenCh }

// UpdateAlert 更新告警推送配置（密钥/口令加密后存储；留空表示不修改）
func (s *Store) UpdateAlert(in AlertUpdate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.cfg.Settings.Alert
	a.Normalize()
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	if in.ClearWeComKey {
		a.WeComKeyEnc = ""
	} else if k := normalizeWeComKey(in.WeComKey); k != "" {
		if len(k) > 128 || strings.ContainsAny(k, "/?&= ") {
			return errors.New("企业微信 Webhook Key 格式不正确")
		}
		enc, err := s.encrypt(k)
		if err != nil {
			return err
		}
		a.WeComKeyEnc = enc
	}
	if in.SMTPHost != nil {
		a.SMTPHost = trimSpace(*in.SMTPHost)
	}
	if in.SMTPPort != nil {
		p := *in.SMTPPort
		if p == 0 {
			p = 465
		}
		if p < 1 || p > 65535 {
			return errors.New("SMTP 端口范围应为 1~65535")
		}
		a.SMTPPort = p
	}
	if in.SMTPUser != nil {
		a.SMTPUser = trimSpace(*in.SMTPUser)
	}
	if in.ClearSMTPPassword {
		a.SMTPPassEnc = ""
	} else if in.SMTPPassword != "" {
		enc, err := s.encrypt(in.SMTPPassword)
		if err != nil {
			return err
		}
		a.SMTPPassEnc = enc
	}
	if in.SMTPFrom != nil {
		a.SMTPFrom = trimSpace(*in.SMTPFrom)
	}
	if in.SMTPTo != nil {
		a.SMTPTo = trimSpace(*in.SMTPTo)
	}
	if in.SMTPInsecure != nil {
		a.SMTPInsecure = *in.SMTPInsecure
	}
	if in.NotifyDelay != nil {
		a.NotifyDelay = *in.NotifyDelay
	}
	if in.NotifyTimeout != nil {
		a.NotifyTimeout = *in.NotifyTimeout
	}
	if in.NotifyNoData != nil {
		a.NotifyNoData = *in.NotifyNoData
	}
	if in.NotifyError != nil {
		a.NotifyError = *in.NotifyError
	}
	if in.NotifyRecover != nil {
		a.NotifyRecover = *in.NotifyRecover
	}
	if in.RepeatMinutes != nil {
		v := *in.RepeatMinutes
		if v < 0 {
			v = 0
		}
		if v > 10080 {
			v = 10080
		}
		a.RepeatMinutes = v
	}
	s.cfg.Settings.Alert = a
	return s.saveLocked()
}

// AlertPublic 告警配置的面向前端视图
func (s *Store) AlertPublic() AlertView {
	s.mu.RLock()
	a := s.cfg.Settings.Alert
	s.mu.RUnlock()
	v := AlertView{
		Enabled:       a.Enabled,
		SMTPHost:      a.SMTPHost,
		SMTPPort:      a.SMTPPort,
		SMTPUser:      a.SMTPUser,
		SMTPPassSet:   a.SMTPPassEnc != "",
		SMTPFrom:      a.SMTPFrom,
		SMTPTo:        a.SMTPTo,
		SMTPInsecure:  a.SMTPInsecure,
		NotifyDelay:   a.NotifyDelay,
		NotifyTimeout: a.NotifyTimeout,
		NotifyNoData:  a.NotifyNoData,
		NotifyError:   a.NotifyError,
		NotifyRecover: a.NotifyRecover,
		RepeatMinutes: a.RepeatMinutes,
	}
	if a.WeComKeyEnc != "" {
		if k, err := s.decrypt(a.WeComKeyEnc); err == nil && k != "" {
			v.WeComConfigured = true
			v.WeComMasked = maskSecret(k)
		}
	}
	return v
}

// AlertSecrets 返回解密后的告警通道密钥与口令（仅服务端发送时使用）
func (s *Store) AlertSecrets() (wecomKey, smtpPass string) {
	s.mu.RLock()
	a := s.cfg.Settings.Alert
	s.mu.RUnlock()
	if a.WeComKeyEnc != "" {
		wecomKey, _ = s.decrypt(a.WeComKeyEnc)
	}
	if a.SMTPPassEnc != "" {
		smtpPass, _ = s.decrypt(a.SMTPPassEnc)
	}
	return
}

// passwordHMAC 访问口令的 HMAC-SHA256（以 secret.key 为密钥，配置里不存明文）
func (s *Store) passwordHMAC(pw string) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte("pw:" + pw))
	return hex.EncodeToString(mac.Sum(nil))
}

// PasswordRequired 是否启用了访问口令
func (s *Store) PasswordRequired() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg.Settings.PasswordHash != ""
}

// CheckPassword 校验访问口令
func (s *Store) CheckPassword(pw string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cfg.Settings.PasswordHash == "" {
		return true
	}
	got := s.passwordHMAC(pw)
	return hmac.Equal([]byte(got), []byte(s.cfg.Settings.PasswordHash))
}

// SessionToken 登录后写入 Cookie 的会话令牌（由 secret.key 派生，改口令/重启后仍有效）
func (s *Store) SessionToken() string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte("session-v1"))
	return hex.EncodeToString(mac.Sum(nil))
}

// CheckSessionToken 校验会话令牌
func (s *Store) CheckSessionToken(tok string) bool {
	return tok != "" && hmac.Equal([]byte(tok), []byte(s.SessionToken()))
}

func (s *Store) encrypt(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.StdEncoding.EncodeToString(ct), nil
}

func (s *Store) decrypt(enc string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("密文损坏")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func newID() string {
	b := make([]byte, 6)
	_, _ = io.ReadFull(rand.Reader, b)
	return hex.EncodeToString(b)
}

// FindConnection 带密码的连接信息（仅在服务端使用）
type ConnWithSecret struct {
	Connection
	Password string
}

func (s *Store) GetConnection(id string) (ConnWithSecret, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.cfg.Connections {
		if c.ID == id {
			pw, _ := s.decrypt(c.PasswordEnc)
			return ConnWithSecret{Connection: c, Password: pw}, true
		}
	}
	return ConnWithSecret{}, false
}

// UpsertConnection 新建或更新连接；password 为空且是更新时保留原密码
func (s *Store) UpsertConnection(in Connection, password string, updatePassword bool) (Connection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	in.Name = trimSpace(in.Name)
	in.Host = trimSpace(in.Host)
	in.Database = trimSpace(in.Database)
	in.Username = trimSpace(in.Username)
	if in.Name == "" {
		in.Name = in.Host
	}
	if in.Type != DBTypeMySQL && in.Type != DBTypePostgres && in.Type != DBTypeSQLServer {
		return Connection{}, errors.New("不支持的数据库类型")
	}
	if in.Host == "" || in.Username == "" || in.Database == "" {
		return Connection{}, errors.New("主机、用户名、数据库名不能为空")
	}
	if in.Port <= 0 {
		in.Port = defaultPort(in.Type)
	}
	in.Normalize()
	if in.ID == "" {
		in.ID = newID()
		enc, err := s.encrypt(password)
		if err != nil {
			return Connection{}, err
		}
		in.PasswordEnc = enc
		s.cfg.Connections = append(s.cfg.Connections, in)
	} else {
		idx := -1
		for i := range s.cfg.Connections {
			if s.cfg.Connections[i].ID == in.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return Connection{}, errors.New("连接不存在")
		}
		old := s.cfg.Connections[idx]
		if updatePassword {
			enc, err := s.encrypt(password)
			if err != nil {
				return Connection{}, err
			}
			in.PasswordEnc = enc
		} else {
			in.PasswordEnc = old.PasswordEnc
		}
		s.cfg.Connections[idx] = in
	}
	if err := s.saveLocked(); err != nil {
		return Connection{}, err
	}
	return in, nil
}

func (s *Store) DeleteConnection(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Connections[:0]
	for _, c := range s.cfg.Connections {
		if c.ID != id {
			out = append(out, c)
		}
	}
	s.cfg.Connections = out
	mon := s.cfg.Monitors[:0]
	for _, m := range s.cfg.Monitors {
		if m.ConnectionID != id {
			mon = append(mon, m)
		}
	}
	s.cfg.Monitors = mon
	return s.saveLocked()
}

func (s *Store) AddMonitor(m Monitor) (Monitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ConnectionID == "" || m.Table == "" || m.Column == "" {
		return Monitor{}, errors.New("连接、表、时间列不能为空")
	}
	exists := false
	for _, c := range s.cfg.Connections {
		if c.ID == m.ConnectionID {
			exists = true
			break
		}
	}
	if !exists {
		return Monitor{}, errors.New("连接不存在")
	}
	if m.WarnMinutes <= 0 {
		m.WarnMinutes = 60
	}
	m.Group = trimSpace(m.Group)
	if m.Group != "" {
		if _, err := validateGroupName(m.Group); err != nil {
			return Monitor{}, err
		}
		s.cfg.Groups = s.groupsLocked()
		if !containsStr(s.cfg.Groups, m.Group) {
			s.cfg.Groups = append(s.cfg.Groups, m.Group)
		}
	}
	if m.TimeoutMinutes <= 0 {
		m.TimeoutMinutes = m.WarnMinutes * 2
	}
	if m.TimeoutMinutes < m.WarnMinutes {
		return Monitor{}, errors.New("超时阈值不能小于延迟阈值")
	}
	for _, old := range s.cfg.Monitors {
		if old.ConnectionID == m.ConnectionID && old.Schema == m.Schema && old.Table == m.Table && old.Column == m.Column {
			return Monitor{}, errors.New("该表的这个时间列已在监控中")
		}
	}
	m.ID = newID()
	m.Label = trimSpace(m.Label)
	if m.Label == "" {
		if m.Schema != "" {
			m.Label = m.Schema + "." + m.Table
		} else {
			m.Label = m.Table
		}
	}
	s.cfg.Monitors = append(s.cfg.Monitors, m)
	if err := s.saveLocked(); err != nil {
		return Monitor{}, err
	}
	return m, nil
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// groupsLocked 返回去重后的分组顺序（含监控项上出现的分组）
func (s *Store) groupsLocked() []string {
	out := []string{}
	seen := map[string]bool{}
	for _, g := range s.cfg.Groups {
		g = trimSpace(g)
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	for _, m := range s.cfg.Monitors {
		g := trimSpace(m.Group)
		if g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	return out
}

func validateGroupName(name string) (string, error) {
	name = trimSpace(name)
	if name == "" {
		return "", errors.New("分组名称不能为空")
	}
	if len([]rune(name)) > 40 {
		return "", errors.New("分组名称不能超过 40 个字")
	}
	return name, nil
}

// Groups 返回全部分组名（按创建顺序）
func (s *Store) Groups() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.groupsLocked()
}

// AddGroup 新建分组；同名幂等返回成功
func (s *Store) AddGroup(name string) ([]string, error) {
	name, err := validateGroupName(name)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Groups = s.groupsLocked()
	if !containsStr(s.cfg.Groups, name) {
		s.cfg.Groups = append(s.cfg.Groups, name)
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.groupsLocked(), nil
}

// RenameGroup 重命名分组并同步组内监控项；目标名称已存在时报错，避免误合并
func (s *Store) RenameGroup(oldName, newName string) ([]string, error) {
	oldName = trimSpace(oldName)
	newName, err := validateGroupName(newName)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Groups = s.groupsLocked()
	idx := -1
	for i, g := range s.cfg.Groups {
		if g == oldName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, errors.New("分组不存在")
	}
	if newName != oldName && containsStr(s.cfg.Groups, newName) {
		return nil, errors.New("该分组名称已存在，请换一个名称")
	}
	s.cfg.Groups[idx] = newName
	for i := range s.cfg.Monitors {
		if trimSpace(s.cfg.Monitors[i].Group) == oldName {
			s.cfg.Monitors[i].Group = newName
		}
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.groupsLocked(), nil
}

// DeleteGroup 删除分组，组内监控项改为「未分组」（监控项本身保留）
func (s *Store) DeleteGroup(name string) ([]string, error) {
	name = trimSpace(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Groups = s.groupsLocked()
	found := false
	out := make([]string, 0, len(s.cfg.Groups))
	for _, g := range s.cfg.Groups {
		if g == name {
			found = true
			continue
		}
		out = append(out, g)
	}
	if !found {
		return nil, errors.New("分组不存在")
	}
	s.cfg.Groups = out
	for i := range s.cfg.Monitors {
		if trimSpace(s.cfg.Monitors[i].Group) == name {
			s.cfg.Monitors[i].Group = ""
		}
	}
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	return s.groupsLocked(), nil
}

// BatchSetMonitorGroup 批量设置监控项分组；group 为空表示取消分组，新分组名自动登记
func (s *Store) BatchSetMonitorGroup(ids []string, group string) (int, []string, error) {
	group = trimSpace(group)
	if group != "" {
		var err error
		group, err = validateGroupName(group)
		if err != nil {
			return 0, nil, err
		}
	}
	idSet := map[string]bool{}
	for _, id := range ids {
		idSet[id] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg.Groups = s.groupsLocked()
	n := 0
	for i := range s.cfg.Monitors {
		if idSet[s.cfg.Monitors[i].ID] {
			s.cfg.Monitors[i].Group = group
			n++
		}
	}
	if n == 0 {
		return 0, nil, errors.New("未找到要设置的监控项")
	}
	if group != "" && !containsStr(s.cfg.Groups, group) {
		s.cfg.Groups = append(s.cfg.Groups, group)
	}
	if err := s.saveLocked(); err != nil {
		return 0, nil, err
	}
	return n, s.groupsLocked(), nil
}

func (s *Store) UpdateMonitor(id string, fn func(*Monitor) error) (Monitor, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.cfg.Monitors {
		if s.cfg.Monitors[i].ID == id {
			m := s.cfg.Monitors[i]
			if err := fn(&m); err != nil {
				return Monitor{}, err
			}
			m.Group = trimSpace(m.Group)
			if m.Group != "" {
				if _, err := validateGroupName(m.Group); err != nil {
					return Monitor{}, err
				}
			}
			s.cfg.Groups = s.groupsLocked()
			if m.Group != "" && !containsStr(s.cfg.Groups, m.Group) {
				s.cfg.Groups = append(s.cfg.Groups, m.Group)
			}
			if m.WarnMinutes <= 0 {
				m.WarnMinutes = 1
			}
			if m.TimeoutMinutes < m.WarnMinutes {
				m.TimeoutMinutes = m.WarnMinutes * 2
			}
			s.cfg.Monitors[i] = m
			if err := s.saveLocked(); err != nil {
				return Monitor{}, err
			}
			return m, nil
		}
	}
	return Monitor{}, errors.New("监控项不存在")
}

func (s *Store) DeleteMonitor(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Monitors[:0]
	for _, m := range s.cfg.Monitors {
		if m.ID != id {
			out = append(out, m)
		}
	}
	s.cfg.Monitors = out
	return s.saveLocked()
}

func trimSpace(s string) string {
	// 简单去首尾空白，避免引入额外依赖
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\n' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\n' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

func defaultPort(t string) int {
	switch t {
	case DBTypeMySQL:
		return 3306
	case DBTypePostgres:
		return 5432
	case DBTypeSQLServer:
		return 1433
	}
	return 0
}
