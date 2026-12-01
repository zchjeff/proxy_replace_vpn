//go:build !agent && !client

// Package store 是 ZZ 服务端的 SQLite 持久层:单写者(单连接)、WAL、
// 按里程碑步进迁移。云/agent/通道/用户/授权/配置版本/留痕全在这一层。
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Store 包装 *sql.DB;单连接串行化读写(规模:数十用户,足够)。
type Store struct {
	db  *sql.DB
	dir string
}

// Open 打开(必要时创建)数据库并执行迁移。
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.Join(dir, "zz.db") +
		"?_pragma=busy_timeout(10000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)" +
		"&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, dir: dir}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Backup 每日 VACUUM INTO 备份(保留 14 天)。
func (s *Store) Backup() error {
	name := filepath.Join(s.dir, "backup-"+time.Now().Format("20060102")+".db")
	if _, err := os.Stat(name); err == nil {
		return nil // 今天已备份
	}
	if _, err := s.db.Exec("VACUUM INTO ?", name); err != nil {
		return err
	}
	entries, _ := os.ReadDir(s.dir)
	cutoff := time.Now().AddDate(0, 0, -14)
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !e.Type().IsRegular() {
			continue
		}
		if len(e.Name()) > 11 && e.Name()[:7] == "backup-" && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
	return nil
}

var migrations = []string{
	// v1:初始 schema
	`
CREATE TABLE IF NOT EXISTS clouds (
  id TEXT PRIMARY KEY,
  display TEXT NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS agents (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  cloud_id TEXT NOT NULL UNIQUE REFERENCES clouds(id),
  name TEXT NOT NULL,
  endpoint TEXT NOT NULL,
  cert_fp TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  last_seen INTEGER NOT NULL DEFAULT 0,
  applied_version INTEGER NOT NULL DEFAULT 0,
  applied_sha256 TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS channels (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  channel_id TEXT NOT NULL UNIQUE,
  cloud_id TEXT NOT NULL REFERENCES clouds(id),
  name TEXT NOT NULL,
  proto TEXT NOT NULL,
  target TEXT NOT NULL,
  max_sessions INTEGER NOT NULL DEFAULT 4,
  idle_timeout_s INTEGER NOT NULL DEFAULT 1800,
  enabled INTEGER NOT NULL DEFAULT 1,
  deleted_at INTEGER,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS groups (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE
);
CREATE TABLE IF NOT EXISTS users (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'active',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS user_groups (
  user_id INTEGER NOT NULL REFERENCES users(id),
  group_id INTEGER NOT NULL REFERENCES groups(id),
  PRIMARY KEY (user_id, group_id)
);
CREATE TABLE IF NOT EXISTS grants (
  group_id INTEGER NOT NULL REFERENCES groups(id),
  channel_id INTEGER NOT NULL REFERENCES channels(id),
  PRIMARY KEY (group_id, channel_id)
);
CREATE TABLE IF NOT EXISTS cloud_policy (
  cloud_id TEXT PRIMARY KEY REFERENCES clouds(id),
  allowed_cidrs TEXT NOT NULL DEFAULT '[]',
  allowed_ports TEXT NOT NULL DEFAULT '[]'
);
CREATE TABLE IF NOT EXISTS config_versions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  cloud_id TEXT NOT NULL,
  version INTEGER NOT NULL,
  blob BLOB NOT NULL,
  sig BLOB NOT NULL,
  sha256 TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  UNIQUE (cloud_id, version)
);
CREATE TABLE IF NOT EXISTS conn_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER,
  channel_id TEXT NOT NULL,
  cloud_id TEXT NOT NULL,
  started_at INTEGER NOT NULL,
  ended_at INTEGER,
  bytes_in INTEGER NOT NULL DEFAULT 0,
  bytes_out INTEGER NOT NULL DEFAULT 0,
  close_reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS change_logs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  actor TEXT NOT NULL,
  action TEXT NOT NULL,
  target TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS client_certs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL REFERENCES users(id),
  serial TEXT NOT NULL UNIQUE,
  public_key_pem TEXT NOT NULL,
  not_after INTEGER NOT NULL,
  revoked INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL REFERENCES users(id),
  kind TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  expires_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS packages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  agent_id INTEGER NOT NULL REFERENCES agents(id),
  token_hash TEXT NOT NULL UNIQUE,
  archive_path TEXT NOT NULL,
  manifest_sha256 TEXT NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL,
  consumed INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);
`,
	// v2:控制台管理员标记
	`ALTER TABLE users ADD COLUMN is_admin INTEGER NOT NULL DEFAULT 0;`,
	// v3:S11 云登记表:网段 cap(出包时写进 agent 本地 cap_cidrs)
	`ALTER TABLE clouds ADD COLUMN cap_cidrs TEXT NOT NULL DEFAULT '[]';`,
	// v4:S11 云清理:云与 agent 软删(行保留→历史日志的 cloud 不孤儿;标识永久占用)
	`
ALTER TABLE clouds ADD COLUMN deleted_at INTEGER;
ALTER TABLE agents ADD COLUMN deleted_at INTEGER;
`,
	// v5:S9/S10 运维数据 + S7 个人授权 + S8 告警/关闭原因
	`
ALTER TABLE clouds ADD COLUMN account TEXT NOT NULL DEFAULT '';
ALTER TABLE clouds ADD COLUMN endpoint TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN last_login INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN stats_json TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN created_by TEXT NOT NULL DEFAULT '';
CREATE TABLE IF NOT EXISTS user_grants (
  user_id INTEGER NOT NULL REFERENCES users(id),
  channel_id INTEGER NOT NULL REFERENCES channels(id),
  PRIMARY KEY (user_id, channel_id)
);
CREATE TABLE IF NOT EXISTS alerts (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  cloud_id TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  resolved_at INTEGER NOT NULL DEFAULT 0,
  note TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_alerts_open ON alerts(resolved_at, id DESC);
`,
	// v6:S4 附加约束(时间段/单会话带宽)
	`
ALTER TABLE channels ADD COLUMN time_from TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN time_to TEXT NOT NULL DEFAULT '';
ALTER TABLE channels ADD COLUMN bandwidth_kbps INTEGER NOT NULL DEFAULT 0;
`,
	// v7:S8 连接日志补来源内网 IP 与目标(审计/排障必需)
	`
ALTER TABLE conn_logs ADD COLUMN source_addr TEXT NOT NULL DEFAULT '';
ALTER TABLE conn_logs ADD COLUMN target TEXT NOT NULL DEFAULT '';
`,
	// v8:S9 证书到期与双指纹轮换窗口
	`
ALTER TABLE agents ADD COLUMN cert_not_after INTEGER NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN prev_cert_fp TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN prev_cert_until INTEGER NOT NULL DEFAULT 0;
`,
}

func (s *Store) migrate() error {
	var v int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("store: migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func now() int64 { return time.Now().Unix() }

// ---- 基础类型 ----

type Cloud struct {
	ID      string `json:"id"`
	Display string `json:"display"`
	// Account / Endpoint 是 S11 云登记表的阿里云账号与 agent 默认公网地址。
	Account  string `json:"account"`
	Endpoint string `json:"endpoint"`
	// CapCIDRs 是本云 VPC 网段 cap(S11 云登记表录入;出包时写进
	// agent 本地 cap.yaml,装机后只能上机改)。
	CapCIDRs []string `json:"cap_cidrs"`
}

type Agent struct {
	ID             int64  `json:"id"`
	CloudID        string `json:"cloud_id"`
	Name           string `json:"name"`
	Endpoint       string `json:"endpoint"`
	CertFP         string `json:"cert_fp"`
	CertNotAfter   int64  `json:"cert_not_after"`
	PrevCertFP     string `json:"prev_cert_fp"`
	PrevCertUntil  int64  `json:"prev_cert_until"`
	Status         string `json:"status"`
	LastSeen       int64  `json:"last_seen"`
	AppliedVersion uint64 `json:"applied_version"`
	AppliedSha256  string `json:"applied_sha256"`
	// StatsJSON 是 agent 最近一次 Stats 上报的原始 JSON(S9 展示 RTT/stream/fd/内存)。
	StatsJSON string `json:"stats_json"`
}

// AgentStats 是 agent Stats 上报的结构化视图。
type AgentStats struct {
	ConfigVersion   uint64 `json:"config_version"`
	ConfigSha256    string `json:"config_sha256"`
	UptimeS         int64  `json:"uptime_s"`
	Streams         int    `json:"streams"`
	Backends        int    `json:"backends"`
	RTTms           int64  `json:"rtt_ms"`
	FD              int    `json:"fd"`
	MemKB           int64  `json:"mem_kb"`
	BackendAttempts int64  `json:"backend_attempts"`
	BackendFailures int64  `json:"backend_failures"`
	// CapCIDRs 是 agent 上报的本机 cap(诊断“allowed 超出 agent 本地 cap”用)。
	CapCIDRs []string `json:"cap_cidrs,omitempty"`
}

// Stats 解析 StatsJSON;空值返回零值。
func (a *Agent) Stats() AgentStats {
	var st AgentStats
	if a != nil && a.StatsJSON != "" {
		_ = json.Unmarshal([]byte(a.StatsJSON), &st)
	}
	return st
}

type Channel struct {
	ID            int64  `json:"id"`
	ChannelID     string `json:"channel_id"`
	CloudID       string `json:"cloud_id"`
	Name          string `json:"name"`
	Proto         string `json:"proto"`
	Target        string `json:"target"`
	MaxSessions   int    `json:"max_sessions"`
	IdleTimeoutS  int    `json:"idle_timeout_s"`
	TimeFrom      string `json:"time_from"`      // HH:MM,空=不限
	TimeTo        string `json:"time_to"`        // HH:MM,空=不限;支持跨零点
	BandwidthKBps int    `json:"bandwidth_kbps"` // 每会话限速 KB/s,0=不限
	Enabled       bool   `json:"enabled"`
	CreatedBy     string `json:"created_by"`
}

type User struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	PasswordHash string `json:"-"`
	Status       string `json:"status"`
	IsAdmin      bool   `json:"is_admin"`
	LastLogin    int64  `json:"last_login"`
}

type CloudPolicy struct {
	AllowedCIDRs []string `json:"allowed_cidrs"`
	AllowedPorts []uint16 `json:"allowed_ports"`
}

// ---- 云 ----

// ErrCloudIDReserved:软删后的云标识永久禁复用(防新云冒用旧标识、历史日志张冠李戴)。
var ErrCloudIDReserved = errors.New("store: 云标识已被删除云占用,永久不可复用")

func (s *Store) UpsertCloud(ctx context.Context, id, display string) error {
	// 软删占名:清理过的云标识永久占用(镜像通道名占用的理由)。
	var deleted sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT deleted_at FROM clouds WHERE id=?`, id).Scan(&deleted)
	if err == nil && deleted.Valid {
		return ErrCloudIDReserved
	}
	if !errors.Is(err, sql.ErrNoRows) && err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO clouds (id, display, created_at) VALUES (?,?,?)
		 ON CONFLICT(id) DO UPDATE SET display=excluded.display`, id, display, now())
	return err
}

// SoftDeleteCloud 清理一朵云(S11 登记行的清理入口,软删):行保留,历史日志
// (conn_logs/change_logs/config_versions 里的 cloud_id)不孤儿;标识永久占用不可复用。
// 前置:该云不得还有未删除通道(含已停用未删的——它们是活行,云没了就是孤儿行)。
// 该云 agent 随云一并软删(一云一 agent,agent 不是独立实体;packages 经外键挂
// 活行不受影响)。返回是否连带清理了 agent,供调用方停隧道与提示。
func (s *Store) SoftDeleteCloud(ctx context.Context, id string) (bool, error) {
	var ch int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM channels WHERE cloud_id=? AND deleted_at IS NULL`, id).Scan(&ch); err != nil {
		return false, err
	}
	if ch > 0 {
		return false, fmt.Errorf("该云还有 %d 条未删除通道,先到通道管理删除(含停用未删的)再清理云", ch)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx,
		`UPDATE clouds SET deleted_at=? WHERE id=? AND deleted_at IS NULL`, now(), id)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, fmt.Errorf("云 %s 不存在或已清理", id)
	}
	res, err = tx.ExecContext(ctx,
		`UPDATE agents SET deleted_at=? WHERE cloud_id=? AND deleted_at IS NULL`, now(), id)
	if err != nil {
		return false, err
	}
	na, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return na > 0, nil
}

// SetCloudCap 写云登记表的网段 cap(S11)。
func (s *Store) SetCloudCap(ctx context.Context, id string, capCIDRs []string) error {
	b, err := json.Marshal(capCIDRs)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE clouds SET cap_cidrs=? WHERE id=?`, string(b), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: cloud %s not found", id)
	}
	return nil
}

// SetCloudMeta 写云登记表的账号与默认 endpoint(S11)。
func (s *Store) SetCloudMeta(ctx context.Context, id, account, endpoint string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE clouds SET account=?, endpoint=? WHERE id=?`, account, endpoint, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: cloud %s not found", id)
	}
	return nil
}

func (s *Store) ListClouds(ctx context.Context) ([]Cloud, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, display, account, endpoint, cap_cidrs FROM clouds WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cloud
	for rows.Next() {
		var c Cloud
		var capRaw string
		if err := rows.Scan(&c.ID, &c.Display, &c.Account, &c.Endpoint, &capRaw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(capRaw), &c.CapCIDRs)
		out = append(out, c)
	}
	return out, rows.Err()
}

// GetCloudPolicy 读云级 allowed 白名单(配置包内容)。
func (s *Store) GetCloudPolicy(ctx context.Context, cloudID string) (CloudPolicy, error) {
	var p CloudPolicy
	var cidrs, ports string
	err := s.db.QueryRowContext(ctx,
		`SELECT allowed_cidrs, allowed_ports FROM cloud_policy WHERE cloud_id=?`, cloudID).
		Scan(&cidrs, &ports)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(cidrs), &p.AllowedCIDRs); err != nil {
		return p, err
	}
	if err := json.Unmarshal([]byte(ports), &p.AllowedPorts); err != nil {
		return p, err
	}
	return p, nil
}

// SetCloudPolicy 写云级 allowed 白名单。
func (s *Store) SetCloudPolicy(ctx context.Context, cloudID string, p CloudPolicy) error {
	cidrs, _ := json.Marshal(p.AllowedCIDRs)
	ports, _ := json.Marshal(p.AllowedPorts)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO cloud_policy (cloud_id, allowed_cidrs, allowed_ports) VALUES (?,?,?)
		 ON CONFLICT(cloud_id) DO UPDATE SET allowed_cidrs=excluded.allowed_cidrs, allowed_ports=excluded.allowed_ports`,
		cloudID, string(cidrs), string(ports))
	return err
}

// ---- agent ----

func (s *Store) UpsertAgent(ctx context.Context, cloudID, name, endpoint, certFP string) (int64, error) {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO agents (cloud_id, name, endpoint, cert_fp, created_at) VALUES (?,?,?,?,?)
		 ON CONFLICT(cloud_id) DO UPDATE SET
		   prev_cert_fp = CASE WHEN agents.cert_fp <> excluded.cert_fp THEN agents.cert_fp ELSE agents.prev_cert_fp END,
		   prev_cert_until = CASE WHEN agents.cert_fp <> excluded.cert_fp THEN ? ELSE agents.prev_cert_until END,
		   name=excluded.name, endpoint=excluded.endpoint, cert_fp=excluded.cert_fp`,
		cloudID, name, endpoint, certFP, now(), now()+24*3600); err != nil {
		return 0, err
	}
	// 同 UpsertGroup:DO UPDATE 不保证 LastInsertId 有效,一律按 cloud_id 回查。
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM agents WHERE cloud_id=?`, cloudID).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// SetAgentCertMeta 记录当前 agent 证书到期时间(展示/轮换提醒用)。
func (s *Store) SetAgentCertMeta(ctx context.Context, cloudID string, notAfter int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET cert_not_after=? WHERE cloud_id=?`, notAfter, cloudID)
	return err
}

func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, cloud_id, name, endpoint, cert_fp, cert_not_after, prev_cert_fp, prev_cert_until, status, last_seen, applied_version, applied_sha256, stats_json FROM agents WHERE deleted_at IS NULL ORDER BY cloud_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.CloudID, &a.Name, &a.Endpoint, &a.CertFP, &a.CertNotAfter, &a.PrevCertFP, &a.PrevCertUntil, &a.Status, &a.LastSeen, &a.AppliedVersion, &a.AppliedSha256, &a.StatsJSON); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// UpdateAgentStats 记录 agent 最近一次 Stats 上报并刷新 last_seen(真心跳)。
func (s *Store) UpdateAgentStats(ctx context.Context, agentID int64, statsJSON string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE agents SET stats_json=?, last_seen=?, status='online' WHERE id=?`, statsJSON, now(), agentID)
	return err
}

// SetAgentCap 记录 agent 上报的本机 cap。cap 与心跳统计共用 stats_json 一列,
// 免得为一条诊断信息单开迁移;读侧统一走 Agent.Stats()。
func (s *Store) SetAgentCap(ctx context.Context, agentID int64, cidrs []string) error {
	if len(cidrs) == 0 {
		return nil
	}
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT stats_json FROM agents WHERE id=?`, agentID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var st AgentStats
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &st)
	}
	st.CapCIDRs = cidrs
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE agents SET stats_json=? WHERE id=?`, string(b), agentID)
	return err
}

func (s *Store) UpdateAgentStatus(ctx context.Context, agentID int64, status string) error {
	// last_seen 只表示“最近一次在线/心跳”,offline 不应刷新它:
	// 否则从未装机的 agent 也会被误判为“曾经上线”,进而刷掉线告警。
	if status == "online" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE agents SET status=?, last_seen=? WHERE id=?`, status, now(), agentID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE agents SET status=? WHERE id=?`, status, agentID)
	return err
}

func (s *Store) UpdateAgentConfigState(ctx context.Context, agentID int64, appliedVersion uint64, appliedSha string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE agents SET applied_version=?, applied_sha256=?, status='online', last_seen=? WHERE id=?`,
		appliedVersion, appliedSha, now(), agentID)
	return err
}

// ---- 通道 ----

// ErrChannelIDReserved / ErrChannelNameReserved:软删后的通道 ID 与通道名都永久禁复用。
var (
	ErrChannelIDReserved   = errors.New("store: channel_id 已被删除通道占用,永久不可复用")
	ErrChannelNameReserved = errors.New("store: 通道名已被删除通道占用,永久不可复用")
)

func (s *Store) UpsertChannel(ctx context.Context, ch *Channel) error {
	// 软删通道占名:channel_id 与名称都永久占用
	var deleted sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT deleted_at FROM channels WHERE channel_id=?`, ch.ChannelID).Scan(&deleted)
	if err == nil && deleted.Valid {
		return ErrChannelIDReserved
	}
	if !errors.Is(err, sql.ErrNoRows) && err != nil {
		return err
	}
	err = s.db.QueryRowContext(ctx, `SELECT deleted_at FROM channels WHERE name=?`, ch.Name).Scan(&deleted)
	if err == nil && deleted.Valid {
		return ErrChannelNameReserved
	}
	if !errors.Is(err, sql.ErrNoRows) && err != nil {
		return err
	}
	enabled := 0
	if ch.Enabled {
		enabled = 1
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO channels (channel_id, cloud_id, name, proto, target, max_sessions, idle_timeout_s, time_from, time_to, bandwidth_kbps, enabled, created_by, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(channel_id) DO UPDATE SET cloud_id=excluded.cloud_id, name=excluded.name, proto=excluded.proto,
		   target=excluded.target, max_sessions=excluded.max_sessions, idle_timeout_s=excluded.idle_timeout_s,
		   time_from=excluded.time_from, time_to=excluded.time_to, bandwidth_kbps=excluded.bandwidth_kbps, enabled=excluded.enabled`,
		ch.ChannelID, ch.CloudID, ch.Name, ch.Proto, ch.Target, ch.MaxSessions, ch.IdleTimeoutS,
		ch.TimeFrom, ch.TimeTo, ch.BandwidthKBps, enabled, ch.CreatedBy, now())
	if err != nil {
		return err
	}
	// 回填主键:新建通道后紧接着写 grants 依赖它(否则授权落到 channel_id=0)。
	return s.db.QueryRowContext(ctx, `SELECT id FROM channels WHERE channel_id=?`, ch.ChannelID).Scan(&ch.ID)
}

func (s *Store) SoftDeleteChannel(ctx context.Context, channelID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE channels SET enabled=0, deleted_at=? WHERE channel_id=?`, now(), channelID)
	return err
}

func scanChannel(row interface{ Scan(...any) error }) (*Channel, error) {
	var ch Channel
	var enabled int
	var deleted sql.NullInt64
	if err := row.Scan(&ch.ID, &ch.ChannelID, &ch.CloudID, &ch.Name, &ch.Proto, &ch.Target,
		&ch.MaxSessions, &ch.IdleTimeoutS, &ch.TimeFrom, &ch.TimeTo, &ch.BandwidthKBps, &enabled, &deleted, &ch.CreatedBy); err != nil {
		return nil, err
	}
	ch.Enabled = enabled != 0
	return &ch, nil
}

const channelCols = `id, channel_id, cloud_id, name, proto, target, max_sessions, idle_timeout_s, time_from, time_to, bandwidth_kbps, enabled, deleted_at, created_by`

func (s *Store) ListChannels(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+channelCols+` FROM channels WHERE deleted_at IS NULL ORDER BY channel_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	return out, rows.Err()
}

// ListChannelsAll 含软删通道,供 channel_id 自动分配求最大编号,
// 保证自动分配永远避开被软删占用的 ID。
func (s *Store) ListChannelsAll(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+channelCols+` FROM channels ORDER BY channel_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	return out, rows.Err()
}

func (s *Store) GetChannel(ctx context.Context, channelID string) (*Channel, error) {
	ch, err := scanChannel(s.db.QueryRowContext(ctx,
		`SELECT `+channelCols+` FROM channels WHERE channel_id=? AND deleted_at IS NULL`, channelID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return ch, err
}

// ListChannelsForUser:经 用户→组→授权→通道 的可见且启用的通道;
// 个人授权(S7 个人授权优先)与组授权取并集。
func (s *Store) ListChannelsForUser(ctx context.Context, userID int64) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT c.id, c.channel_id, c.cloud_id, c.name, c.proto, c.target, c.max_sessions, c.idle_timeout_s,
		       c.time_from, c.time_to, c.bandwidth_kbps, c.enabled, c.deleted_at, c.created_by
		FROM channels c
		LEFT JOIN grants g ON g.channel_id = c.id
		LEFT JOIN user_groups ug ON ug.group_id = g.group_id AND ug.user_id = ?
		LEFT JOIN user_grants ugr ON ugr.channel_id = c.id AND ugr.user_id = ?
		WHERE (ug.user_id IS NOT NULL OR ugr.user_id IS NOT NULL) AND c.deleted_at IS NULL AND c.enabled = 1
		ORDER BY c.channel_id`, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	return out, rows.Err()
}

// UserHasGrant:用户是否对该通道有授权(组授权或个人授权;不筛 enabled ——
// 停用通道报 E2002 而不是 E2001,语义区分「无授权」与「通道停用」)。
func (s *Store) UserHasGrant(ctx context.Context, userID int64, channelID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM channels c
		WHERE c.channel_id = ? AND c.deleted_at IS NULL AND (
		  EXISTS (SELECT 1 FROM grants g JOIN user_groups ug ON ug.group_id = g.group_id
		          WHERE g.channel_id = c.id AND ug.user_id = ?)
		  OR EXISTS (SELECT 1 FROM user_grants ugr WHERE ugr.channel_id = c.id AND ugr.user_id = ?))`,
		channelID, userID, userID).Scan(&n)
	return n > 0, err
}

// GrantUser / RevokeUser 是个人授权(S7;个人授权优先于组授权,无 deny 规则)。
func (s *Store) GrantUser(ctx context.Context, userID, channelRowID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_grants (user_id, channel_id) VALUES (?,?) ON CONFLICT DO NOTHING`, userID, channelRowID)
	return err
}

func (s *Store) RevokeUser(ctx context.Context, userID, channelRowID int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM user_grants WHERE user_id=? AND channel_id=?`, userID, channelRowID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrGrantNotFound
	}
	return nil
}

// ListUserGrants 是个人授权视图(通道 channel_id 列表)。
func (s *Store) ListUserGrants(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.channel_id FROM user_grants ug JOIN channels c ON c.id = ug.channel_id
		WHERE ug.user_id=? AND c.deleted_at IS NULL ORDER BY c.channel_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		out = append(out, cid)
	}
	return out, rows.Err()
}

// ListChannelsForCloud:一云的存活通道(配置包构建用;含停用,配置包
// 里停用通道不发——只发 enabled)。
func (s *Store) ListChannelsForCloud(ctx context.Context, cloudID string) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+channelCols+` FROM channels WHERE cloud_id=? AND deleted_at IS NULL AND enabled=1 ORDER BY channel_id`, cloudID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		ch, err := scanChannel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ch)
	}
	return out, rows.Err()
}

// ---- 用户 / 组 / 授权 ----

func (s *Store) UpsertUser(ctx context.Context, name, passwordHash string) (int64, error) {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO users (name, password_hash, created_at) VALUES (?,?,?)
		 ON CONFLICT(name) DO UPDATE SET password_hash=excluded.password_hash, status='active'`,
		name, passwordHash, now()); err != nil {
		return 0, err
	}
	// 同 UpsertGroup:DO UPDATE 不保证 LastInsertId 有效,一律按 name 回查。
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM users WHERE name=?`, name).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	var u User
	var admin int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, status, is_admin, last_login FROM users WHERE name=?`, name).
		Scan(&u.ID, &u.Name, &u.PasswordHash, &u.Status, &admin, &u.LastLogin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.IsAdmin = admin != 0
	return &u, nil
}

func (s *Store) SetUserStatus(ctx context.Context, userID int64, status string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET status=? WHERE id=?`, status, userID)
	return err
}

// SetUserPassword 仅更新密码哈希,不动 status(与 UpsertUser 不同——后者会把
// status 强设回 active,改密时绝不能用来免副作用地换哈希)。
func (s *Store) SetUserPassword(ctx context.Context, userID int64, passwordHash string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash=? WHERE id=?`, passwordHash, userID)
	return err
}

// RevokeUserTokens 删除某账号的全部登录 token(改密后调用:在线会话已持有
// 用户状态继续可用,但断线/重连时 token 校验落空,须重新登录)。
func (s *Store) RevokeUserTokens(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE user_id=?`, userID)
	return err
}

func (s *Store) UserByID(ctx context.Context, userID int64) (*User, error) {
	var u User
	var admin int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, status, is_admin, last_login FROM users WHERE id=?`, userID).
		Scan(&u.ID, &u.Name, &u.PasswordHash, &u.Status, &admin, &u.LastLogin)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	u.IsAdmin = admin != 0
	return &u, nil
}

// SetAdmin 设置/取消管理员标记(控制台登录需要 is_admin=1)。
func (s *Store) SetAdmin(ctx context.Context, userID int64, admin bool) error {
	v := 0
	if admin {
		v = 1
	}
	_, err := s.db.ExecContext(ctx, `UPDATE users SET is_admin=? WHERE id=?`, v, userID)
	return err
}

// ListUsers 全部用户(控制台用户管理页)。
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, name, password_hash, status, is_admin, last_login FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var admin int
		if err := rows.Scan(&u.ID, &u.Name, &u.PasswordHash, &u.Status, &admin, &u.LastLogin); err != nil {
			return nil, err
		}
		u.IsAdmin = admin != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// SetUserLastLogin 记录登录成功时间(S7 最近登录)。
func (s *Store) SetUserLastLogin(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET last_login=? WHERE id=?`, now(), userID)
	return err
}

// UserGroupNames 返回用户所属组名(S7 用户表展示)。
func (s *Store) UserGroupNames(ctx context.Context, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT g.name FROM user_groups ug JOIN groups g ON g.id = ug.group_id
		WHERE ug.user_id=? ORDER BY g.name`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Store) UpsertGroup(ctx context.Context, name string) (int64, error) {
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO groups (name) VALUES (?) ON CONFLICT(name) DO NOTHING`, name); err != nil {
		return 0, err
	}
	// ON CONFLICT DO NOTHING 命中冲突时不产生新 rowid,LastInsertId 会返回本连接
	// 上一条 INSERT 的陈旧值(长驻进程必然拿到错的 id):一律按 name 回查。
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM groups WHERE name=?`, name).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// ErrGroupExists:改成的组名已被其它组占用(组名 UNIQUE)。
var ErrGroupExists = errors.New("store: 组名已被占用")

// RenameGroup 改组名:id 不变,成员与通道授权自动保留(它们都按 group_id 关联)。
// 新名与其它组重名时返回 ErrGroupExists;组不存在时返回错误。
func (s *Store) RenameGroup(ctx context.Context, groupID int64, newName string) error {
	// 先查重名(排除自身),给出明确的业务错误,而不是把 SQLite 的 UNIQUE 报错透传。
	var dupID int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id FROM groups WHERE name=? AND id<>?`, newName, groupID).Scan(&dupID)
	if err == nil {
		return ErrGroupExists
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE groups SET name=? WHERE id=?`, newName, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: 组 %d 不存在", groupID)
	}
	return nil
}

// DeleteGroup 删除组,并在同一事务里清掉它的 grants 与 user_groups。
// 库开了 foreign_keys=1,必须先删子表再删组行。
// 返回被删组原持有的通道 channel_id 与成员用户名,供上层断开存量会话与留痕。
func (s *Store) DeleteGroup(ctx context.Context, groupID int64) (channels []string, members []string, err error) {
	channels, _ = s.GroupGrants(ctx, groupID)
	members, _ = s.GroupMembers(ctx, groupID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM grants WHERE group_id=?`, groupID); err != nil {
		return nil, nil, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM user_groups WHERE group_id=?`, groupID); err != nil {
		return nil, nil, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM groups WHERE id=?`, groupID)
	if err != nil {
		return nil, nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil, fmt.Errorf("store: 组 %d 不存在", groupID)
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, err
	}
	return channels, members, nil
}

func (s *Store) AddUserToGroup(ctx context.Context, userID, groupID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_groups (user_id, group_id) VALUES (?,?) ON CONFLICT DO NOTHING`, userID, groupID)
	return err
}

// RemoveUserFromGroup 把用户移出一个组。
func (s *Store) RemoveUserFromGroup(ctx context.Context, userID, groupID int64) error {
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM user_groups WHERE user_id=? AND group_id=?`, userID, groupID)
	return err
}

func (s *Store) Grant(ctx context.Context, groupID int64, channelRowID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO grants (group_id, channel_id) VALUES (?,?) ON CONFLICT DO NOTHING`, groupID, channelRowID)
	return err
}

// ErrGrantNotFound:取消授权时该组并没有这条授权(可能已被取消过)。
var ErrGrantNotFound = errors.New("store: 该组没有此通道授权(可能已取消)")

func (s *Store) Revoke(ctx context.Context, groupID int64, channelRowID int64) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM grants WHERE group_id=? AND channel_id=?`, groupID, channelRowID)
	if err != nil {
		return err
	}
	// 删 0 行也返回 nil 会让 UI 在授权仍在时假报「已取消」,必须显式报错。
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrGrantNotFound
	}
	return nil
}

// Group 是授权组。
type Group struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// ListGroups 全部组。
func (s *Store) ListGroups(ctx context.Context) ([]Group, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM groups ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Group
	for rows.Next() {
		var g Group
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// GroupGrants 是组授权视图(通道名列表)。
func (s *Store) GroupGrants(ctx context.Context, groupID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.channel_id FROM grants g JOIN channels c ON c.id = g.channel_id
		WHERE g.group_id=? AND c.deleted_at IS NULL ORDER BY c.channel_id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid string
		if err := rows.Scan(&cid); err != nil {
			return nil, err
		}
		out = append(out, cid)
	}
	return out, rows.Err()
}

// GroupMembers 是组成员用户名。
func (s *Store) GroupMembers(ctx context.Context, groupID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT u.name FROM user_groups ug JOIN users u ON u.id = ug.user_id
		WHERE ug.group_id=? ORDER BY u.name`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// ---- 配置版本 ----

func (s *Store) SaveConfigVersion(ctx context.Context, cloudID string, version uint64, blob, sig []byte, sha string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO config_versions (cloud_id, version, blob, sig, sha256, created_at) VALUES (?,?,?,?,?,?)`,
		cloudID, version, blob, sig, sha, now())
	return err
}

func (s *Store) LatestConfig(ctx context.Context, cloudID string) (blob, sig []byte, version uint64, sha string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT blob, sig, version, sha256 FROM config_versions WHERE cloud_id=? ORDER BY version DESC LIMIT 1`,
		cloudID).Scan(&blob, &sig, &version, &sha)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, 0, "", nil
	}
	return
}

func (s *Store) NextVersion(ctx context.Context, cloudID string) (uint64, error) {
	var v sql.NullInt64
	if err := s.db.QueryRowContext(ctx,
		`SELECT MAX(version) FROM config_versions WHERE cloud_id=?`, cloudID).Scan(&v); err != nil {
		return 0, err
	}
	return uint64(v.Int64) + 1, nil
}

// ---- 留痕 ----

func (s *Store) ConnStart(ctx context.Context, userID int64, channelID, cloudID, sourceAddr, target string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO conn_logs (user_id, channel_id, cloud_id, source_addr, target, started_at) VALUES (?,?,?,?,?,?)`,
		userID, channelID, cloudID, sourceAddr, target, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) ConnEnd(ctx context.Context, id int64, bytesIn, bytesOut int64, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE conn_logs SET ended_at=?, bytes_in=?, bytes_out=?, close_reason=? WHERE id=?`,
		now(), bytesIn, bytesOut, reason, id)
	return err
}

// CountConnLogs 统计某通道的连接留痕数(验收/测试用)。
func (s *Store) CountConnLogs(ctx context.Context, channelID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM conn_logs WHERE channel_id=?`, channelID).Scan(&n)
	return n, err
}

// ConnLog 是连接留痕行。
type ConnLog struct {
	ID          int64  `json:"id"`
	UserName    string `json:"user"`
	ChannelID   string `json:"channel_id"`
	CloudID     string `json:"cloud_id"`
	SourceAddr  string `json:"source_addr"`
	Target      string `json:"target"`
	StartedAt   int64  `json:"started_at"`
	EndedAt     int64  `json:"ended_at"`
	BytesIn     int64  `json:"bytes_in"`
	BytesOut    int64  `json:"bytes_out"`
	CloseReason string `json:"close_reason"`
}

// ListConnLogs 最近 limit 条连接留痕(带用户名)。
func (s *Store) ListConnLogs(ctx context.Context, limit int) ([]ConnLog, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.id, COALESCE(u.name,'?'), l.channel_id, l.cloud_id, l.source_addr, l.target, l.started_at, COALESCE(l.ended_at,0), l.bytes_in, l.bytes_out, l.close_reason
		FROM conn_logs l LEFT JOIN users u ON u.id = l.user_id
		ORDER BY l.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConnLog
	for rows.Next() {
		var l ConnLog
		if err := rows.Scan(&l.ID, &l.UserName, &l.ChannelID, &l.CloudID, &l.SourceAddr, &l.Target, &l.StartedAt, &l.EndedAt, &l.BytesIn, &l.BytesOut, &l.CloseReason); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ChangeLog 是操作留痕行。
type ChangeLog struct {
	ID        int64  `json:"id"`
	Actor     string `json:"actor"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Detail    string `json:"detail"`
	CreatedAt int64  `json:"created_at"`
}

// ListChangeLogs 最近 limit 条操作留痕。
func (s *Store) ListChangeLogs(ctx context.Context, limit int) ([]ChangeLog, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor, action, target, detail, created_at FROM change_logs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChangeLog
	for rows.Next() {
		var l ChangeLog
		if err := rows.Scan(&l.ID, &l.Actor, &l.Action, &l.Target, &l.Detail, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListConnLogsByChannel 某通道最近 limit 条连接留痕(S5 通道详情)。
func (s *Store) ListConnLogsByChannel(ctx context.Context, channelID string, limit int) ([]ConnLog, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.id, COALESCE(u.name,'?'), l.channel_id, l.cloud_id, l.source_addr, l.target, l.started_at, COALESCE(l.ended_at,0), l.bytes_in, l.bytes_out, l.close_reason
		FROM conn_logs l LEFT JOIN users u ON u.id = l.user_id
		WHERE l.channel_id=? ORDER BY l.id DESC LIMIT ?`, channelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConnLog
	for rows.Next() {
		var l ConnLog
		if err := rows.Scan(&l.ID, &l.UserName, &l.ChannelID, &l.CloudID, &l.SourceAddr, &l.Target, &l.StartedAt, &l.EndedAt, &l.BytesIn, &l.BytesOut, &l.CloseReason); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// ListChangeLogsByTarget 某对象(通道 id 等)最近 limit 条操作留痕(S5 通道详情)。
func (s *Store) ListChangeLogsByTarget(ctx context.Context, target string, limit int) ([]ChangeLog, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, actor, action, target, detail, created_at FROM change_logs WHERE target=? ORDER BY id DESC LIMIT ?`, target, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ChangeLog
	for rows.Next() {
		var l ChangeLog
		if err := rows.Scan(&l.ID, &l.Actor, &l.Action, &l.Target, &l.Detail, &l.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (s *Store) Log(ctx context.Context, actor, action, target, detail string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO change_logs (actor, action, target, detail, created_at) VALUES (?,?,?,?,?)`,
		actor, action, target, detail, now())
	return err
}

// Alert 是 S8/S2 的告警行(指纹不匹配、心跳超时、配置被拒、隧道异常等)。
type Alert struct {
	ID         int64  `json:"id"`
	CloudID    string `json:"cloud_id"`
	Kind       string `json:"kind"`
	Detail     string `json:"detail"`
	CreatedAt  int64  `json:"created_at"`
	ResolvedAt int64  `json:"resolved_at"`
	Note       string `json:"note"`
}

// AddAlert 写一条告警;同一云同一 kind 在 10 分钟内合并,避免刷屏。
func (s *Store) AddAlert(ctx context.Context, cloudID, kind, detail string) error {
	var id int64
	var created int64
	err := s.db.QueryRowContext(ctx,
		`SELECT id, created_at FROM alerts WHERE cloud_id=? AND kind=? AND resolved_at=0 ORDER BY id DESC LIMIT 1`,
		cloudID, kind).Scan(&id, &created)
	if err == nil && now()-created < 600 {
		_, err = s.db.ExecContext(ctx, `UPDATE alerts SET detail=?, created_at=? WHERE id=?`, detail, now(), id)
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO alerts (cloud_id, kind, detail, created_at) VALUES (?,?,?,?)`, cloudID, kind, detail, now())
	return err
}

// ListAlerts 最近 limit 条告警;includeResolved=false 只看未处理。
func (s *Store) ListAlerts(ctx context.Context, limit int, includeResolved bool) ([]Alert, error) {
	q := `SELECT id, cloud_id, kind, detail, created_at, resolved_at, note FROM alerts`
	if !includeResolved {
		q += ` WHERE resolved_at=0`
	}
	q += ` ORDER BY id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Alert
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.ID, &a.CloudID, &a.Kind, &a.Detail, &a.CreatedAt, &a.ResolvedAt, &a.Note); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ResolveAlert 标记已处理并记备注。
func (s *Store) ResolveAlert(ctx context.Context, id int64, note string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE alerts SET resolved_at=?, note=? WHERE id=? AND resolved_at=0`, now(), note, id)
	return err
}

// ---- 设备证书 ----

type ClientCert struct {
	ID           int64  `json:"id"`
	UserID       int64  `json:"user_id"`
	Serial       string `json:"serial"`
	PublicKeyPEM string `json:"public_key_pem"`
	NotAfter     int64  `json:"not_after"`
	Revoked      bool   `json:"revoked"`
	CreatedAt    int64  `json:"created_at"`
}

func (s *Store) SaveClientCert(ctx context.Context, userID int64, serial, pubPEM string, notAfter int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO client_certs (user_id, serial, public_key_pem, not_after, created_at) VALUES (?,?,?,?,?)
		 ON CONFLICT(serial) DO NOTHING`, userID, serial, pubPEM, notAfter, now())
	return err
}

func (s *Store) ListClientCerts(ctx context.Context, userID int64) ([]ClientCert, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, serial, public_key_pem, not_after, revoked, created_at
		 FROM client_certs WHERE user_id=? ORDER BY id DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClientCert
	for rows.Next() {
		var c ClientCert
		var revoked int
		if err := rows.Scan(&c.ID, &c.UserID, &c.Serial, &c.PublicKeyPEM, &c.NotAfter, &revoked, &c.CreatedAt); err != nil {
			return nil, err
		}
		c.Revoked = revoked != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

func (s *Store) ClientCertBySerial(ctx context.Context, serial string) (*ClientCert, error) {
	var c ClientCert
	var revoked int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, user_id, serial, public_key_pem, not_after, revoked FROM client_certs WHERE serial=?`, serial).
		Scan(&c.ID, &c.UserID, &c.Serial, &c.PublicKeyPEM, &c.NotAfter, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Revoked = revoked != 0
	return &c, nil
}

func (s *Store) RevokeClientCert(ctx context.Context, serial string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE client_certs SET revoked=1 WHERE serial=?`, serial)
	return err
}

func (s *Store) CountClientCerts(ctx context.Context, userID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM client_certs WHERE user_id=? AND revoked=0`, userID).Scan(&n)
	return n, err
}

// ---- token ----

func (s *Store) SaveToken(ctx context.Context, userID int64, kind, tokenHash string, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO tokens (user_id, kind, token_hash, expires_at, created_at) VALUES (?,?,?,?,?)`,
		userID, kind, tokenHash, expiresAt, now())
	return err
}

func (s *Store) TokenByHash(ctx context.Context, tokenHash string) (userID int64, kind string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT user_id, kind FROM tokens WHERE token_hash=? AND expires_at > ?`, tokenHash, now()).
		Scan(&userID, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	return
}

func (s *Store) DeleteToken(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tokens WHERE token_hash=?`, tokenHash)
	return err
}

// ---- 安装包 ----

// DeletePackagesForCloud 删除某云旧的安装包行并返回待清理的归档路径。
// 重新出包会作废旧的一次性链接;归档里的 agent.key 不应长期留存。
func (s *Store) DeletePackagesForCloud(ctx context.Context, cloudID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT archive_path FROM packages WHERE agent_id IN (SELECT id FROM agents WHERE cloud_id=?)`, cloudID)
	if err != nil {
		return nil, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		paths = append(paths, p)
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM packages WHERE agent_id IN (SELECT id FROM agents WHERE cloud_id=?)`, cloudID); err != nil {
		return nil, err
	}
	return paths, nil
}

// PurgeExpiredPackages 删除过期/已消费的安装包行并返回归档路径。
func (s *Store) PurgeExpiredPackages(ctx context.Context, nowUnix int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT archive_path FROM packages WHERE consumed=1 OR expires_at <= ?`, nowUnix)
	if err != nil {
		return nil, err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		paths = append(paths, p)
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM packages WHERE consumed=1 OR expires_at <= ?`, nowUnix); err != nil {
		return nil, err
	}
	return paths, nil
}

// PurgeLogsBefore 删除 cutoff 之前的连接日志与操作留痕(保留 90 天)。
func (s *Store) PurgeLogsBefore(ctx context.Context, cutoff int64) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM conn_logs WHERE (ended_at > 0 AND ended_at < ?) OR (ended_at = 0 AND started_at < ?)`,
		cutoff, cutoff); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM change_logs WHERE created_at < ?`, cutoff)
	return err
}

func (s *Store) SavePackage(ctx context.Context, agentID int64, tokenHash, archivePath, manifestSha string, expiresAt int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO packages (agent_id, token_hash, archive_path, manifest_sha256, expires_at, created_at) VALUES (?,?,?,?,?,?)`,
		agentID, tokenHash, archivePath, manifestSha, expiresAt, now())
	return err
}

func (s *Store) ConsumePackage(ctx context.Context, tokenHash string) (archivePath string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT archive_path FROM packages WHERE token_hash=? AND consumed=0 AND expires_at > ?`, tokenHash, now()).
		Scan(&archivePath)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE packages SET consumed=1 WHERE token_hash=?`, tokenHash)
	return archivePath, err
}
