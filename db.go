package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
)

const (
	dialTimeout    = 6 * time.Second
	queryTimeout   = 15 * time.Second
	checkQueryTime = 15 * time.Second
)

// TableRef 数据库表引用
type TableRef struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
}

// ColumnRef 候选时间列
type ColumnRef struct {
	Name     string `json:"name"`
	DataType string `json:"dataType"`
}

func openConn(c ConnWithSecret) (*sql.DB, error) {
	if c.Host == "" {
		return nil, fmt.Errorf("主机不能为空")
	}
	port := c.Port
	if port <= 0 {
		port = defaultPort(c.Type)
	}
	addr := net.JoinHostPort(c.Host, strconv.Itoa(port))

	var driver, dsn string
	switch c.Type {
	case DBTypeMySQL:
		cfg := mysql.NewConfig()
		cfg.User = c.Username
		cfg.Passwd = c.Password
		cfg.Net = "tcp"
		cfg.Addr = addr
		cfg.DBName = c.Database
		cfg.Timeout = dialTimeout
		// 读/写超时不写死在驱动层：由每次查询的 context 超时（「单次查询超时」设置）统一控制，
		// 否则大表扫描超过驱动层默认 15 秒会被强行断连并报 invalid connection
		cfg.ReadTimeout = 0
		cfg.WriteTimeout = 0
		cfg.AllowNativePasswords = true
		cfg.ParseTime = true
		driver = "mysql"
		dsn = cfg.FormatDSN()
	case DBTypePostgres:
		u := &url.URL{
			Scheme: "postgres",
			User:   url.UserPassword(c.Username, c.Password),
			Host:   addr,
			Path:   "/" + c.Database,
		}
		q := u.Query()
		q.Set("sslmode", "disable")
		q.Set("connect_timeout", strconv.Itoa(int(dialTimeout/time.Second)))
		u.RawQuery = q.Encode()
		driver = "pgx"
		dsn = u.String()
	case DBTypeSQLServer:
		u := &url.URL{
			Scheme: "sqlserver",
			User:   url.UserPassword(c.Username, c.Password),
			Host:   addr,
		}
		q := u.Query()
		q.Set("database", c.Database)
		q.Set("encrypt", "disable")
		q.Set("dial timeout", strconv.Itoa(int(dialTimeout/time.Second)))
		q.Set("connection timeout", strconv.Itoa(int(dialTimeout/time.Second)))
		u.RawQuery = q.Encode()
		driver = "sqlserver"
		dsn = u.String()
	default:
		return nil, fmt.Errorf("不支持的数据库类型: %s", c.Type)
	}

	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	maxOpen, maxIdle, life, idle := c.poolParams()
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(life)
	db.SetConnMaxIdleTime(idle)
	return db, nil
}

func pingDB(ctx context.Context, c ConnWithSecret) error {
	db, err := openConn(c)
	if err != nil {
		return err
	}
	defer db.Close()
	pctx, cancel := context.WithTimeout(ctx, dialTimeout+3*time.Second)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		return friendlyErr(err)
	}
	return nil
}

func friendlyErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// 去掉 DSN/连接串里可能带出的敏感信息
	if i := strings.Index(msg, "@"); i > 0 && strings.Contains(msg, "://") {
		return fmt.Errorf("连接失败（请检查地址、账号和密码）")
	}
	return fmt.Errorf("%s", msg)
}

func quoteIdent(dbType, name string) string {
	switch dbType {
	case DBTypeMySQL:
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	case DBTypePostgres:
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	case DBTypeSQLServer:
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return name
}

func qualifiedTable(dbType string, schema, table string) string {
	if schema == "" {
		return quoteIdent(dbType, table)
	}
	switch dbType {
	case DBTypeMySQL:
		return quoteIdent(dbType, schema) + "." + quoteIdent(dbType, table)
	default:
		return quoteIdent(dbType, schema) + "." + quoteIdent(dbType, table)
	}
}

// listTables 列出库中的基础表
func listTables(ctx context.Context, c ConnWithSecret) ([]TableRef, error) {
	db, err := openConn(c)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var rows *sql.Rows
	switch c.Type {
	case DBTypeMySQL:
		rows, err = db.QueryContext(qctx,
			`SELECT TABLE_SCHEMA, TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME`,
			c.Database)
	case DBTypePostgres:
		rows, err = db.QueryContext(qctx,
			`SELECT table_schema, table_name FROM information_schema.tables WHERE table_type = 'BASE TABLE' AND table_schema NOT IN ('pg_catalog', 'information_schema') ORDER BY table_schema, table_name`)
	case DBTypeSQLServer:
		rows, err = db.QueryContext(qctx,
			`SELECT TABLE_SCHEMA, TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_SCHEMA, TABLE_NAME`)
	default:
		return nil, fmt.Errorf("不支持的数据库类型: %s", c.Type)
	}
	if err != nil {
		return nil, friendlyErr(err)
	}
	defer rows.Close()
	var out []TableRef
	for rows.Next() {
		var t TableRef
		if err := rows.Scan(&t.Schema, &t.Table); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, friendlyErr(err)
	}
	return out, nil
}

// listTimeColumns 列出表中可作为时间判断的列
func listTimeColumns(ctx context.Context, c ConnWithSecret, schema, table string) ([]ColumnRef, error) {
	db, err := openConn(c)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	qctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var rows *sql.Rows
	switch c.Type {
	case DBTypeMySQL:
		rows, err = db.QueryContext(qctx,
			`SELECT COLUMN_NAME, DATA_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND DATA_TYPE IN ('datetime','timestamp','date') ORDER BY ORDINAL_POSITION`,
			c.Database, table)
	case DBTypePostgres:
		rows, err = db.QueryContext(qctx,
			`SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = $1 AND table_name = $2 AND data_type IN ('timestamp without time zone','timestamp with time zone','date') ORDER BY ordinal_position`,
			schema, table)
	case DBTypeSQLServer:
		rows, err = db.QueryContext(qctx,
			`SELECT COLUMN_NAME, DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = @p1 AND TABLE_NAME = @p2 AND DATA_TYPE IN ('datetime','datetime2','smalldatetime','datetimeoffset','date') ORDER BY ORDINAL_POSITION`,
			schema, table)
	default:
		return nil, fmt.Errorf("不支持的数据库类型: %s", c.Type)
	}
	if err != nil {
		return nil, friendlyErr(err)
	}
	defer rows.Close()
	var out []ColumnRef
	for rows.Next() {
		var col ColumnRef
		if err := rows.Scan(&col.Name, &col.DataType); err != nil {
			return nil, err
		}
		out = append(out, col)
	}
	if err := rows.Err(); err != nil {
		return nil, friendlyErr(err)
	}
	return out, nil
}

// CheckResult 单次检查的原始结果
type CheckResult struct {
	Latest     string
	HasLatest  bool
	AgeSeconds int64
	HasAge     bool
	FastPath   bool // 是否由「主键末行」快速路径直接得出
}

// primaryKeyColumn 返回单列主键的列名；无主键或复合主键返回空（此时不做快速路径，直接全表 MAX）
func primaryKeyColumn(ctx context.Context, db *sql.DB, dbType, schema, table string) string {
	var query string
	switch dbType {
	case DBTypeMySQL:
		query = `SELECT COLUMN_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND INDEX_NAME = 'PRIMARY' ORDER BY SEQ_IN_INDEX`
	case DBTypePostgres:
		query = `SELECT kcu.column_name FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage kcu ON tc.constraint_name = kcu.constraint_name AND tc.table_schema = kcu.table_schema AND tc.table_name = kcu.table_name WHERE tc.constraint_type = 'PRIMARY KEY' AND tc.table_schema = $1 AND tc.table_name = $2`
	case DBTypeSQLServer:
		query = `SELECT kcu.COLUMN_NAME FROM INFORMATION_SCHEMA.TABLE_CONSTRAINTS tc JOIN INFORMATION_SCHEMA.KEY_COLUMN_USAGE kcu ON tc.CONSTRAINT_NAME = kcu.CONSTRAINT_NAME AND tc.TABLE_SCHEMA = kcu.TABLE_SCHEMA AND tc.TABLE_NAME = kcu.TABLE_NAME WHERE tc.CONSTRAINT_TYPE = 'PRIMARY KEY' AND tc.TABLE_SCHEMA = @p1 AND tc.TABLE_NAME = @p2`
	default:
		return ""
	}
	rows, err := db.QueryContext(ctx, query, schema, table)
	if err != nil {
		return ""
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return ""
		}
		cols = append(cols, name)
	}
	rows.Close()
	if len(cols) != 1 {
		return ""
	}
	return cols[0]
}

// checkMonitorDB 检查指定表时间列的新鲜度：
// 先走「主键末行」快速路径（按主键倒序取一行，开销极小）；末行时间已达到正常范围就直接返回，
// 否则（或没有单列主键）回退到 MAX 全表精确查询。距今时长均按数据库自身时间计算。
func checkMonitorDB(ctx context.Context, db *sql.DB, dbType, schema, table, column string, timeoutSec int, freshWithinSec int64) (CheckResult, error) {
	if timeoutSec < 5 {
		timeoutSec = 30
	}
	qctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	qt := qualifiedTable(dbType, schema, table)
	qc := quoteIdent(dbType, column)

	pk := primaryKeyColumn(qctx, db, dbType, schema, table)
	if pk != "" {
		qpk := quoteIdent(dbType, pk)
		var fastQuery string
		switch dbType {
		case DBTypeMySQL:
			fastQuery = "SELECT DATE_FORMAT(" + qc + ", '%Y-%m-%d %H:%i:%s'), TIMESTAMPDIFF(SECOND, " + qc + ", NOW()) FROM " + qt + " ORDER BY " + qpk + " DESC LIMIT 1"
		case DBTypePostgres:
			fastQuery = "SELECT to_char(" + qc + ", 'YYYY-MM-DD HH24:MI:SS'), COALESCE(trunc(EXTRACT(EPOCH FROM (now() - " + qc + ")))::bigint, NULL) FROM " + qt + " ORDER BY " + qpk + " DESC LIMIT 1"
		case DBTypeSQLServer:
			fastQuery = "SELECT TOP 1 CONVERT(varchar(19), " + qc + ", 120), DATEDIFF_BIG(SECOND, " + qc + ", GETDATE()) FROM " + qt + " ORDER BY " + qpk + " DESC"
		}
		var flatest sql.NullString
		var fage sql.NullInt64
		err := db.QueryRowContext(qctx, fastQuery).Scan(&flatest, &fage)
		if err == nil && flatest.Valid && fage.Valid {
			age := fage.Int64
			if age < 0 {
				age = 0
			}
			// 末行已够新：MAX(时间列) 只会更新，判定安全，无需全表扫描
			if age <= freshWithinSec {
				return CheckResult{Latest: flatest.String, HasLatest: true, AgeSeconds: age, HasAge: true, FastPath: true}, nil
			}
		} else if err != nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
			return CheckResult{}, fmt.Errorf("查询超时（超过 %d 秒未返回）。表数据量大或 %s 列缺少索引时，可增大查询超时或给该列建索引", timeoutSec, column)
		}
	}

	var query string
	switch dbType {
	case DBTypeMySQL:
		query = "SELECT DATE_FORMAT(MAX(" + qc + "), '%Y-%m-%d %H:%i:%s'), TIMESTAMPDIFF(SECOND, MAX(" + qc + "), NOW()) FROM " + qt
	case DBTypePostgres:
		query = "SELECT to_char(MAX(" + qc + "), 'YYYY-MM-DD HH24:MI:SS'), COALESCE(trunc(EXTRACT(EPOCH FROM (now() - MAX(" + qc + "))))::bigint, NULL) FROM " + qt
	case DBTypeSQLServer:
		query = "SELECT CONVERT(varchar(19), MAX(" + qc + "), 120), DATEDIFF_BIG(SECOND, MAX(" + qc + "), GETDATE()) FROM " + qt
	default:
		return CheckResult{}, fmt.Errorf("不支持的数据库类型: %s", dbType)
	}

	var res CheckResult
	var latest sql.NullString
	var age sql.NullInt64
	if err := db.QueryRowContext(qctx, query).Scan(&latest, &age); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return CheckResult{}, fmt.Errorf("查询超时（超过 %d 秒未返回）。表数据量大或 %s 列缺少索引时，可增大查询超时或给该列建索引", timeoutSec, column)
		}
		return CheckResult{}, friendlyErr(err)
	}
	if latest.Valid {
		res.Latest = latest.String
		res.HasLatest = true
	}
	if age.Valid {
		res.AgeSeconds = age.Int64
		res.HasAge = true
	}
	if res.HasAge && res.AgeSeconds < 0 {
		// 数据时间晚于数据库当前时间（时钟偏差/预生成数据），按 0 处理
		res.AgeSeconds = 0
	}
	return res, nil
}