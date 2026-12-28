package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	StatusNormal  = "normal"
	StatusDelay   = "delay"
	StatusTimeout = "timeout"
	StatusNoData  = "nodata"
	StatusError   = "error"
)

// 同时查询数据库的并发上限，避免大量监控项同时全表扫描把库压垮
const checkConcurrency = 4

// MonitorStatus 面向页面的监控项状态
type MonitorStatus struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	Group          string `json:"group,omitempty"`
	ConnectionID   string `json:"connectionId"`
	ConnectionName string `json:"connectionName"`
	ConnectionType string `json:"connectionType"`
	Schema         string `json:"schema,omitempty"`
	Table          string `json:"table"`
	Column         string `json:"column"`
	Latest         string `json:"latest,omitempty"`
	HasLatest      bool   `json:"hasLatest"`
	AgeSeconds     *int64 `json:"ageSeconds,omitempty"`
	FastPath       bool   `json:"fastPath,omitempty"`
	Status         string `json:"status"`
	Error          string `json:"error,omitempty"`
	WarnMinutes    int    `json:"warnMinutes"`
	TimeoutMinutes int    `json:"timeoutMinutes"`
	Enabled        bool   `json:"enabled"`
	CheckedAt      string `json:"checkedAt,omitempty"`
}

type poolEntry struct {
	fp  string
	db  *sql.DB
	sem chan struct{} // 并发查询槽位：容量 = 该连接允许的最大连接数（默认 1）
	max int
}

// Checker 定时检查所有监控项并缓存结果
type Checker struct {
	store *Store

	checkMu sync.Mutex // 串行化检测，避免并发重复查库

	poolMu sync.Mutex
	pool   map[string]*poolEntry // 每个数据库配置只维护一条连接

	mu          sync.RWMutex
	results     map[string]MonitorStatus
	lastCheckAt time.Time

	alerter *Alerter
}

func NewChecker(store *Store) *Checker {
	return &Checker{store: store, pool: map[string]*poolEntry{}, results: map[string]MonitorStatus{}, alerter: NewAlerter(store)}
}

func (c *Checker) Start(ctx context.Context) {
	c.CheckAll(ctx)
	for {
		interval := c.store.Settings().IntervalSec
		if interval < 5 {
			interval = 30
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(interval) * time.Second):
			c.CheckAll(ctx)
		}
	}
}

func connFingerprint(cs ConnWithSecret) string {
	maxOpen, maxIdle, life, idle := cs.poolParams()
	return cs.Type + "|" + cs.Host + "|" + strconv.Itoa(cs.Port) + "|" + cs.Database + "|" + cs.Username + "|" + cs.PasswordEnc +
		"|" + strconv.Itoa(maxOpen) + "|" + strconv.Itoa(maxIdle) + "|" + life.String() + "|" + idle.String()
}

// getPool 返回该数据库配置的连接池；连接参数或连接池配置变化时重建
func (c *Checker) getPool(cs ConnWithSecret) (*poolEntry, error) {
	fp := connFingerprint(cs)
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	if e, ok := c.pool[cs.ID]; ok && e.fp == fp {
		return e, nil
	}
	if e, ok := c.pool[cs.ID]; ok {
		_ = e.db.Close()
		delete(c.pool, cs.ID)
	}
	db, err := openConn(cs)
	if err != nil {
		return nil, err
	}
	maxOpen, _, _, _ := cs.poolParams()
	e := &poolEntry{fp: fp, db: db, sem: make(chan struct{}, maxOpen), max: maxOpen}
	c.pool[cs.ID] = e
	return e, nil
}

// prunePools 关闭已删除或已变更的连接
func (c *Checker) prunePools(keep map[string]string) {
	c.poolMu.Lock()
	defer c.poolMu.Unlock()
	for id, e := range c.pool {
		if fp, ok := keep[id]; !ok || fp != e.fp {
			_ = e.db.Close()
			delete(c.pool, id)
		}
	}
}

// isConnErr 判断是否是连接层面的瞬时错误（可换新连接重试一次）
func isConnErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) {
		return true
	}
	msg := strings.ToLower(err.Error())
	for _, k := range []string{"invalid connection", "bad connection", "broken pipe", "connection reset", "unexpected eof", "server has gone away"} {
		if strings.Contains(msg, k) {
			return true
		}
	}
	return false
}

// CheckAll 并发检查全部启用的监控项；多次触发会排队串行执行
func (c *Checker) CheckAll(ctx context.Context) {
	c.checkMu.Lock()
	defer c.checkMu.Unlock()

	cfg := c.store.Snapshot()
	settings := c.store.Settings()
	timeoutSec := settings.QueryTimeoutSec
	if timeoutSec < 5 {
		timeoutSec = 30
	}

	connMap := map[string]Connection{}
	secrets := map[string]ConnWithSecret{}
	keep := map[string]string{}
	for _, conn := range cfg.Connections {
		connMap[conn.ID] = conn
		if cs, ok := c.store.GetConnection(conn.ID); ok {
			secrets[conn.ID] = cs
			keep[conn.ID] = connFingerprint(cs)
		}
	}
	c.prunePools(keep)

	now := time.Now()
	// 清理已删除监控项的旧结果
	c.mu.Lock()
	valid := make(map[string]bool, len(cfg.Monitors))
	for _, m := range cfg.Monitors {
		valid[m.ID] = true
	}
	for id := range c.results {
		if !valid[id] {
			delete(c.results, id)
		}
	}
	c.mu.Unlock()
	var wg sync.WaitGroup
	sem := make(chan struct{}, checkConcurrency)
	var roundMu sync.Mutex
	var round []MonitorStatus // 本轮检测完成的监控项结果（用于状态变化告警）

	for _, m := range cfg.Monitors {
		conn, ok := connMap[m.ConnectionID]
		if !ok {
			continue
		}
		label := m.Label
		if label == "" {
			label = m.Table
		}
		base := MonitorStatus{
			ID:             m.ID,
			Label:          label,
			Group:          m.Group,
			ConnectionID:   m.ConnectionID,
			ConnectionName: conn.Name,
			ConnectionType: conn.Type,
			Schema:         m.Schema,
			Table:          m.Table,
			Column:         m.Column,
			WarnMinutes:    m.WarnMinutes,
			TimeoutMinutes: m.TimeoutMinutes,
			Enabled:        m.Enabled,
		}
		if !m.Enabled {
			base.Status = "disabled"
			base.CheckedAt = now.Format("2006-01-02 15:04:05")
			c.mu.Lock()
			c.results[m.ID] = base
			c.mu.Unlock()
			continue
		}

		wg.Add(1)
		go func(m Monitor, base MonitorStatus, cs ConnWithSecret) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			st := base
			e, err := c.getPool(cs)
			if err != nil {
				st.Status = StatusError
				st.Error = err.Error()
			} else {
				// 同一数据库同时最多执行 max 个查询（默认 1 个），其余监控项排队等待
				warnSec := int64(m.WarnMinutes) * 60
				e.sem <- struct{}{}
				res, err := checkMonitorDB(ctx, e.db, cs.Type, m.Schema, m.Table, m.Column, timeoutSec, warnSec)
				if err != nil && isConnErr(err) {
					if e.max == 1 {
						// 单连接：连接失效时原地重连再重试一次
						if newDB, e2 := openConn(cs); e2 == nil {
							_ = e.db.Close()
							e.db = newDB
							res, err = checkMonitorDB(ctx, e.db, cs.Type, m.Schema, m.Table, m.Column, timeoutSec, warnSec)
						}
					} else {
						// 多连接：坏连接由 database/sql 自动丢弃重开，直接重试一次
						res, err = checkMonitorDB(ctx, e.db, cs.Type, m.Schema, m.Table, m.Column, timeoutSec, warnSec)
					}
				}
				<-e.sem
				if err != nil {
					log.Printf("[check] %s/%s 失败: %v", m.Schema, m.Table, err)
				}
				if err != nil {
					st.Status = StatusError
					st.Error = err.Error()
				} else if !res.HasLatest || !res.HasAge {
					st.Status = StatusNoData
				} else {
					age := res.AgeSeconds
					st.Latest = res.Latest
					st.HasLatest = true
					st.FastPath = res.FastPath
					st.AgeSeconds = &age
					timeoutMinSec := int64(m.TimeoutMinutes) * 60
					switch {
					case age <= warnSec:
						st.Status = StatusNormal
					case age <= timeoutMinSec:
						st.Status = StatusDelay
					default:
						st.Status = StatusTimeout
					}
				}
			}
			// 检测时间取该项实际完成查询的时刻（不是整轮开始时刻）
			st.CheckedAt = time.Now().Format("2006-01-02 15:04:05")
			// 每查完一项立即写入，页面无需等整轮结束就能看到最新结果
			c.mu.Lock()
			c.results[m.ID] = st
			c.lastCheckAt = time.Now()
			c.mu.Unlock()
			roundMu.Lock()
			round = append(round, st)
			roundMu.Unlock()
		}(m, base, secrets[m.ConnectionID])
	}
	wg.Wait()

	c.mu.Lock()
	c.lastCheckAt = time.Now()
	c.mu.Unlock()

	// 整轮结束后统一评估状态变化并推送告警（聚合为一条消息）
	c.alerter.Process(round)
}

// Snapshot 返回按配置顺序排列的状态列表与汇总
func (c *Checker) Snapshot() ([]MonitorStatus, time.Time) {
	cfg := c.store.Snapshot()
	c.mu.RLock()
	defer c.mu.RUnlock()
	list := make([]MonitorStatus, 0, len(cfg.Monitors))
	for _, m := range cfg.Monitors {
		if st, ok := c.results[m.ID]; ok {
			// 展示属性以最新配置为准：改分组/重命名分组/改标签后无需等下一轮慢查询完成即可生效
			label := m.Label
			if label == "" {
				label = m.Table
			}
			st.Label = label
			st.Group = m.Group
			st.ConnectionID = m.ConnectionID
			st.Schema = m.Schema
			st.Table = m.Table
			st.Column = m.Column
			st.WarnMinutes = m.WarnMinutes
			st.TimeoutMinutes = m.TimeoutMinutes
			st.Enabled = m.Enabled
			if !m.Enabled {
				st.Status = "disabled"
				st.Error = ""
			}
			list = append(list, st)
			continue
		}
		label := m.Label
		if label == "" {
			label = m.Table
		}
		list = append(list, MonitorStatus{
			ID: m.ID, Label: label, Group: m.Group, ConnectionID: m.ConnectionID,
			Schema: m.Schema, Table: m.Table, Column: m.Column,
			WarnMinutes: m.WarnMinutes, TimeoutMinutes: m.TimeoutMinutes,
			Enabled: m.Enabled, Status: "pending",
		})
	}
	return list, c.lastCheckAt
}

// TriggerAsync 请求后台立即检查一次
func (c *Checker) TriggerAsync(ctx context.Context) {
	go c.CheckAll(ctx)
}
