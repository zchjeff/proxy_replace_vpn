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
  totp_secret TEXT NOT NULL DEFAULT '',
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
	Status         string `json:"status"`
	LastSeen       int64  `json:"last_seen"`
	AppliedVersion uint64 `json:"applied_version"`
	AppliedSha256  string `json:"applied_sha256"`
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
	Enabled       bool   `json:"enabled"`
}

type User struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	PasswordHash string `json:"-"`
	TOTPSecret   string `json:"-"`
	Status       string `json:"status"`
	IsAdmin      bool   `json:"is_admin"`
}

type CloudPolicy struct {
	AllowedCIDRs []string `json:"allowed_cidrs"`
	AllowedPorts []uint16 `json:"allowed_ports"`
}

// ---- 云 ----

func (s *Store) UpsertCloud(ctx context.Context, id, display string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO clouds (id, display, created_at) VALUES (?,?,?)
		 ON CONFLICT(id) DO UPDATE SET display=excluded.display`, id, display, now())
	return err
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

func (s *Store) ListClouds(ctx context.Context) ([]Cloud, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, display, cap_cidrs FROM clouds ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Cloud
	for rows.Next() {
		var c Cloud
		var capRaw string
		if err := rows.Scan(&c.ID, &c.Display, &capRaw); err != nil {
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
		 ON CONFLICT(cloud_id) DO UPDATE SET name=excluded.name, endpoint=excluded.endpoint, cert_fp=excluded.cert_fp`,
		cloudID, name, endpoint, certFP, now()); err != nil {
		return 0, err
	}
	// 同 UpsertGroup:DO UPDATE 不保证 LastInsertId 有效,一律按 cloud_id 回查。
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM agents WHERE cloud_id=?`, cloudID).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

func (s *Store) ListAgents(ctx context.Context) ([]Agent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, cloud_id, name, endpoint, cert_fp, status, last_seen, applied_version, applied_sha256 FROM agents ORDER BY cloud_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.CloudID, &a.Name, &a.Endpoint, &a.CertFP, &a.Status, &a.LastSeen, &a.AppliedVersion, &a.AppliedSha256); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (s *Store) UpdateAgentStatus(ctx context.Context, agentID int64, status string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE agents SET status=?, last_seen=? WHERE id=?`, status, now(), agentID)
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
		`INSERT INTO channels (channel_id, cloud_id, name, proto, target, max_sessions, idle_timeout_s, enabled, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(channel_id) DO UPDATE SET cloud_id=excluded.cloud_id, name=excluded.name, proto=excluded.proto,
		   target=excluded.target, max_sessions=excluded.max_sessions, idle_timeout_s=excluded.idle_timeout_s, enabled=excluded.enabled`,
		ch.ChannelID, ch.CloudID, ch.Name, ch.Proto, ch.Target, ch.MaxSessions, ch.IdleTimeoutS, enabled, now())
	return err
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
		&ch.MaxSessions, &ch.IdleTimeoutS, &enabled, &deleted); err != nil {
		return nil, err
	}
	ch.Enabled = enabled != 0
	return &ch, nil
}

const channelCols = `id, channel_id, cloud_id, name, proto, target, max_sessions, idle_timeout_s, enabled, deleted_at`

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

// ListChannelsForUser:经 用户→组→授权→通道 的可见且启用的通道。
func (s *Store) ListChannelsForUser(ctx context.Context, userID int64) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT c.id, c.channel_id, c.cloud_id, c.name, c.proto, c.target, c.max_sessions, c.idle_timeout_s, c.enabled, c.deleted_at
		FROM channels c
		JOIN grants g ON g.channel_id = c.id
		JOIN user_groups ug ON ug.group_id = g.group_id
		WHERE ug.user_id = ? AND c.deleted_at IS NULL AND c.enabled = 1
		ORDER BY c.channel_id`, userID)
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

// UserHasGrant:用户是否对该通道有授权(不筛 enabled —— 停用通道报
// E2002 而不是 E2001,语义区分「无授权」与「通道停用」)。
func (s *Store) UserHasGrant(ctx context.Context, userID int64, channelID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM grants g
		JOIN user_groups ug ON ug.group_id = g.group_id
		JOIN channels c ON c.id = g.channel_id
		WHERE ug.user_id = ? AND c.channel_id = ? AND c.deleted_at IS NULL`, userID, channelID).Scan(&n)
	return n > 0, err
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
		`SELECT id, name, password_hash, totp_secret, status, is_admin FROM users WHERE name=?`, name).
		Scan(&u.ID, &u.Name, &u.PasswordHash, &u.TOTPSecret, &u.Status, &admin)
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

func (s *Store) UserByID(ctx context.Context, userID int64) (*User, error) {
	var u User
	var admin int
	err := s.db.QueryRowContext(ctx,
		`SELECT id, name, password_hash, totp_secret, status, is_admin FROM users WHERE id=?`, userID).
		Scan(&u.ID, &u.Name, &u.PasswordHash, &u.TOTPSecret, &u.Status, &admin)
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
		`SELECT id, name, password_hash, totp_secret, status, is_admin FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		var u User
		var admin int
		if err := rows.Scan(&u.ID, &u.Name, &u.PasswordHash, &u.TOTPSecret, &u.Status, &admin); err != nil {
			return nil, err
		}
		u.IsAdmin = admin != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) SetTOTP(ctx context.Context, userID int64, secret string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET totp_secret=? WHERE id=?`, secret, userID)
	return err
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

func (s *Store) AddUserToGroup(ctx context.Context, userID, groupID int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO user_groups (user_id, group_id) VALUES (?,?) ON CONFLICT DO NOTHING`, userID, groupID)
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

func (s *Store) ConnStart(ctx context.Context, userID int64, channelID, cloudID string) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO conn_logs (user_id, channel_id, cloud_id, started_at) VALUES (?,?,?,?)`,
		userID, channelID, cloudID, now())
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
	ID        int64  `json:"id"`
	UserName  string `json:"user"`
	ChannelID string `json:"channel_id"`
	CloudID   string `json:"cloud_id"`
	StartedAt int64  `json:"started_at"`
	EndedAt   int64  `json:"ended_at"`
	BytesIn   int64  `json:"bytes_in"`
	BytesOut  int64  `json:"bytes_out"`
}

// ListConnLogs 最近 limit 条连接留痕(带用户名)。
func (s *Store) ListConnLogs(ctx context.Context, limit int) ([]ConnLog, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT l.id, COALESCE(u.name,'?'), l.channel_id, l.cloud_id, l.started_at, COALESCE(l.ended_at,0), l.bytes_in, l.bytes_out
		FROM conn_logs l LEFT JOIN users u ON u.id = l.user_id
		ORDER BY l.id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConnLog
	for rows.Next() {
		var l ConnLog
		if err := rows.Scan(&l.ID, &l.UserName, &l.ChannelID, &l.CloudID, &l.StartedAt, &l.EndedAt, &l.BytesIn, &l.BytesOut); err != nil {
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
		SELECT l.id, COALESCE(u.name,'?'), l.channel_id, l.cloud_id, l.started_at, COALESCE(l.ended_at,0), l.bytes_in, l.bytes_out
		FROM conn_logs l LEFT JOIN users u ON u.id = l.user_id
		WHERE l.channel_id=? ORDER BY l.id DESC LIMIT ?`, channelID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ConnLog
	for rows.Next() {
		var l ConnLog
		if err := rows.Scan(&l.ID, &l.UserName, &l.ChannelID, &l.CloudID, &l.StartedAt, &l.EndedAt, &l.BytesIn, &l.BytesOut); err != nil {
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

// ---- 设备证书 ----

type ClientCert struct {
	ID        int64  `json:"id"`
	UserID    int64  `json:"user_id"`
	Serial    string `json:"serial"`
	PublicKeyPEM string `json:"public_key_pem"`
	NotAfter  int64  `json:"not_after"`
	Revoked   bool   `json:"revoked"`
}

func (s *Store) SaveClientCert(ctx context.Context, userID int64, serial, pubPEM string, notAfter int64) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO client_certs (user_id, serial, public_key_pem, not_after, created_at) VALUES (?,?,?,?,?)
		 ON CONFLICT(serial) DO NOTHING`, userID, serial, pubPEM, notAfter, now())
	return err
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
