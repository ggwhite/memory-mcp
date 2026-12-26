// Package db 以 SQLite 儲存記憶、observation、mental model 與 Obsidian 筆記索引，並提供全文與語意檢索。
package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/embed"

	_ "modernc.org/sqlite"
)

// Memory 一筆持久記憶。
type Memory struct {
	ID       int64     `json:"id"`
	Type     string    `json:"type"`
	Content  string    `json:"content"`
	Tags     string    `json:"tags"`
	Project  string    `json:"project"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
	Redacted int       `json:"redacted,omitempty"`
	// Source 記憶的來源：user（預設）、llm:<provider/model>（LLM 產生）、compact（月度彙整）。
	Source string `json:"source,omitempty"`
	// Supersedes 只在 Store 時使用：這筆新記憶取代的舊記憶 id，會在同一個 transaction 內刪除。
	Supersedes []int64 `json:"supersedes,omitempty"`
}

// ListOptions 列表查詢參數。
type ListOptions struct {
	Type  string
	Limit int
	Since string
}

// Stats 記憶統計。
type Stats struct {
	Total    int            `json:"total"`
	ByType   map[string]int `json:"by_type"`
	Earliest string         `json:"earliest"`
	Latest   string         `json:"latest"`
}

// Store 記憶儲存後端的操作介面，*DB（本機 SQLite）與 httpapi.Client
// （透過 HTTP 轉發到遠端 memory-mcp）都實作此介面，讓 CLI／MCP server
// 可以不分本機或遠端統一呼叫。
type Store interface {
	Store(mem *Memory) (int64, error)
	Get(id int64) (*Memory, error)
	GetMany(ids []int64) ([]Memory, error)
	Timeline(id int64, before, after int) ([]Memory, error)
	Update(id int64, content string) error
	Delete(id int64) error
	List(opts ListOptions) ([]Memory, error)
	Search(opts SearchOptions) ([]SearchResult, error)
	Stats() (*Stats, error)
	Context(opts ContextOptions) (string, error)
	ExportAll() ([]Memory, error)
	ImportBatch(memories []Memory) (int, error)
	Close() error
}

// DB SQLite 資料庫連線。
type DB struct {
	db       *sql.DB
	embedder embed.Embedder
	vectors  vectorCache
}

// ErrSupersededNotFound 被取代（或被合併刪除）的舊記憶 id 不存在；用 errors.Is 判斷。
var ErrSupersededNotFound = errors.New("superseded memory not found")

// sourceOrUser 空字串視為 user，讓舊版 export 與一般 Store 都落在預設來源。
func sourceOrUser(s string) string {
	if s == "" {
		return "user"
	}
	return s
}

// Open 開啟或建立 SQLite 資料庫，自動建立目錄與 schema。
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	// WAL 允許併發讀 + 單一寫（寫不擋讀），busy_timeout 讓多個 session 的
	// serve process 遇到寫鎖時等待而非立即回報 readonly/busy。
	// _txlock=immediate 讓交易一開始就取得寫鎖（這裡的交易都會寫入）：先讀後寫的交易在升級成寫鎖時
	// 若撞到別人的寫入，會不等 busy_timeout 立刻回 SQLITE_BUSY。
	// mmap 讓 hook 這種只活幾十毫秒的 process 直接讀系統的檔案快取，不必逐頁 pread。
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"+
		"&_pragma=mmap_size(268435456)&_txlock=immediate", path)
	sqlDB, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	// 舊 DB 切成 WAL 需要獨占鎖，且不會套用 busy_timeout：多個 process 同時開啟時落敗者會立刻 SQLITE_BUSY。
	// WAL 設定寫進檔案、由勝出者完成，所以落敗者忽略 BUSY 即可（其餘操作仍依 busy_timeout 等待）。
	if _, err := sqlDB.Exec(`PRAGMA journal_mode=WAL`); err != nil && !strings.Contains(err.Error(), "SQLITE_BUSY") {
		sqlDB.Close()
		return nil, fmt.Errorf("set wal: %w", err)
	}
	if err := migrate(sqlDB); err != nil {
		sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &DB{db: sqlDB}, nil
}

// Close 關閉資料庫連線。
func (d *DB) Close() error {
	d.vectors.mu.Lock()
	d.vectors.drop()
	d.vectors.mu.Unlock()
	return d.db.Close()
}

const (
	memoryCols   = `m.id, m.type, m.content, m.tags, m.project, m.created, m.updated, m.source`
	selectMemory = `SELECT ` + memoryCols + ` FROM memories m`
	newestFirst  = ` ORDER BY m.created DESC, m.id DESC`
)

// scanMemoryAnd 掃描 memoryCols 與其後的額外欄位。
func scanMemoryAnd(rows *sql.Rows, m *Memory, extra ...any) error {
	dest := []any{
		&m.ID, &m.Type, &m.Content, &m.Tags, &m.Project,
		stamp{&m.Created}, stamp{&m.Updated}, &m.Source,
	}
	return rows.Scan(append(dest, extra...)...)
}

func scanMemory(rows *sql.Rows, m *Memory) error {
	return scanMemoryAnd(rows, m)
}

// queryMemories 以 clause（WHERE／ORDER BY／LIMIT）查詢記憶；錯誤加上 op 前綴。
func (d *DB) queryMemories(op, clause string, args ...any) ([]Memory, error) {
	out, err := collect(context.Background(), d, scanMemory, selectMemory+clause, args...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	return out, nil
}

// Store 儲存一筆記憶（寫入前先 Sanitize，mem.Content／mem.Redacted 會被回寫），回傳 auto-increment ID。
// mem.Supersedes 有值時，舊記憶全部存在才寫入，並在同一個 transaction 內刪掉。
func (d *DB) Store(mem *Memory) (int64, error) {
	return d.storeReplacing(mem, "", mem.Supersedes)
}

// StoreMerged 寫入一筆合併後的記憶（created 沿用 mem.Created，零值則為現在），並在同一個
// transaction 內刪除 ids。任一 id 不存在就整筆失敗、不做任何變更。供 compact 使用。
func (d *DB) StoreMerged(mem *Memory, ids []int64) (int64, error) {
	var created string
	if !mem.Created.IsZero() {
		created = mem.Created.UTC().Format(timeLayout)
	}
	return d.storeReplacing(mem, created, ids)
}

// storeReplacing 驗證 ids 全部存在後，於單一 transaction 寫入 mem 並刪除 ids；embedding
// 由 memory_embeddings 的 ON DELETE CASCADE 一併刪除。created 為空字串時用現在時間。
// mem.Supersedes 會回寫成去重後實際刪除的 id。
func (d *DB) storeReplacing(mem *Memory, created string, ids []int64) (int64, error) {
	clean, redacted := Sanitize(mem.Content)
	if clean == "" {
		return 0, ErrEmptyAfterSanitize
	}
	ids = uniq(ids)
	tx, err := d.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store begin: %w", err)
	}
	defer tx.Rollback()

	var missing []string
	for _, id := range ids {
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM memories WHERE id = ?`, id).Scan(&one); errors.Is(err, sql.ErrNoRows) {
			missing = append(missing, fmt.Sprintf("#%d", id))
		} else if err != nil {
			return 0, fmt.Errorf("check superseded #%d: %w", id, err)
		}
	}
	if len(missing) > 0 {
		return 0, fmt.Errorf("%w: %s", ErrSupersededNotFound, strings.Join(missing, " "))
	}
	var id int64
	err = tx.QueryRow(
		`INSERT INTO memories (type, content, tags, project, created, source)
		 VALUES (?, ?, ?, ?, COALESCE(NULLIF(?, ''), `+nowSQL+`), ?) RETURNING id`,
		mem.Type, clean, mem.Tags, mem.Project, created, sourceOrUser(mem.Source)).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	for _, old := range ids {
		if _, err := tx.Exec(`DELETE FROM memories WHERE id = ?`, old); err != nil {
			return 0, fmt.Errorf("delete superseded #%d: %w", old, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store commit: %w", err)
	}
	mem.Content, mem.Redacted, mem.Supersedes = clean, redacted, ids
	d.tryEmbed(id, clean)
	return id, nil
}

// uniq 去除重複值，保留第一次出現的順序；沒有元素時回 nil。
func uniq[T comparable](in []T) []T {
	var out []T
	seen := make(map[T]bool, len(in))
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// Get 依 ID 取得一筆記憶。
func (d *DB) Get(id int64) (*Memory, error) {
	found, err := d.queryMemories("get", ` WHERE m.id = ?`, id)
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("get: %w", sql.ErrNoRows)
	}
	return &found[0], nil
}

// GetMany 依傳入順序取得多筆記憶，找不到的 ID 略過。
func (d *DB) GetMany(ids []int64) ([]Memory, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	found, err := d.queryMemories("get many", ` WHERE m.id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]Memory, len(found))
	for _, m := range found {
		byID[m.ID] = m
	}
	var out []Memory
	for _, id := range ids {
		if m, ok := byID[id]; ok {
			out = append(out, m)
		}
	}
	return out, nil
}

// timelineMax Timeline 前後各自最多回傳的筆數。
const timelineMax = 10

// Timeline 回傳同 project 依時間排序、以 id 為中心的前後記憶（含中心，舊到新）。
func (d *DB) Timeline(id int64, before, after int) ([]Memory, error) {
	center, err := d.Get(id)
	if err != nil {
		return nil, fmt.Errorf("timeline: %w", err)
	}
	created := center.Created.Format(timeLayout)
	out, err := d.queryMemories("timeline before",
		` WHERE m.project = ? AND (m.created, m.id) < (?, ?)`+newestFirst+` LIMIT ?`,
		center.Project, created, id, min(max(before, 0), timelineMax))
	if err != nil {
		return nil, err
	}
	next, err := d.queryMemories("timeline after",
		` WHERE m.project = ? AND (m.created, m.id) > (?, ?) ORDER BY m.created, m.id LIMIT ?`,
		center.Project, created, id, min(max(after, 0), timelineMax))
	if err != nil {
		return nil, err
	}
	slices.Reverse(out)
	return append(append(out, *center), next...), nil
}

// Update 更新指定記憶的內容（寫入前先 Sanitize）。
func (d *DB) Update(id int64, content string) error {
	content, _ = Sanitize(content)
	if content == "" {
		return ErrEmptyAfterSanitize
	}
	err := d.execOne("update", fmt.Sprintf("memory %d not found", id),
		`UPDATE memories SET content = ?, updated = `+nowSQL+` WHERE id = ?`, content, id)
	if err == nil {
		d.tryEmbed(id, content)
	}
	return err
}

// Delete 刪除指定記憶。
func (d *DB) Delete(id int64) error {
	return d.execOne("delete", fmt.Sprintf("memory %d not found", id), `DELETE FROM memories WHERE id = ?`, id)
}

// parseSince 把 Nd 轉成 SQLite 的時間修飾詞「-N days」。
func parseSince(s string) (string, error) {
	num, ok := strings.CutSuffix(s, "d")
	if !ok {
		return "", fmt.Errorf("invalid since format %q, expected Nd", s)
	}
	n, err := strconv.Atoi(num)
	if err != nil {
		return "", fmt.Errorf("invalid since format %q: %w", s, err)
	}
	if n <= 0 {
		return "", fmt.Errorf("invalid since %q: duration must be positive", s)
	}
	return fmt.Sprintf("-%d days", n), nil
}

// List 列出記憶，支援 type 過濾、since 時間範圍、limit 筆數。
func (d *DB) List(opts ListOptions) ([]Memory, error) {
	var f filter
	f.addIf("m.type = ?", opts.Type)
	if opts.Since != "" {
		ago, err := parseSince(opts.Since)
		if err != nil {
			return nil, err
		}
		f.add("m.created >= strftime('%Y-%m-%dT%H:%M:%S','now', ?)", ago)
	}
	if opts.Limit <= 0 {
		opts.Limit = -1 // SQLite 的負數 LIMIT 表示不限
	}
	return d.queryMemories("list", f.where()+newestFirst+" LIMIT ?", append(f.args, opts.Limit)...)
}

// SummariesOlderThan 列出 created 早於 olderThan（Nd 格式）的 summary，依 created、id 由舊到新；
// project 非空時只列該 project。
func (d *DB) SummariesOlderThan(olderThan, project string) ([]Memory, error) {
	ago, err := parseSince(olderThan)
	if err != nil {
		return nil, err
	}
	var f filter
	f.add(`m.type = 'summary' AND m.created < strftime('%Y-%m-%dT%H:%M:%S','now', ?)`, ago)
	f.addIf("m.project = ?", project)
	return d.queryMemories("summaries older than", f.where()+` ORDER BY m.created, m.id`, f.args...)
}

// RecentMemories 回傳 project 中 types 類型合計最新的 limit 筆記憶，由新到舊。
func (d *DB) RecentMemories(project string, limit int, types ...string) ([]Memory, error) {
	list, _ := json.Marshal(types)
	return d.queryMemories("recent memories", ` WHERE m.project = ? AND m.type IN (SELECT value FROM json_each(?))`+newestFirst+` LIMIT ?`,
		project, string(list), limit)
}

// MaxMemoryID 回傳 project 最大的記憶 id，沒有記憶時回 0。
func (d *DB) MaxMemoryID(project string) (n int64, err error) {
	if err = d.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM memories WHERE project = ?`, project).Scan(&n); err != nil {
		return 0, fmt.Errorf("max memory id: %w", err)
	}
	return n, nil
}

// MemoryProjects 列出有 typ 類型記憶的所有 project（含空字串），依名稱排序。
func (d *DB) MemoryProjects(typ string) ([]string, error) {
	out, err := collect(context.Background(), d, scanString,
		`SELECT DISTINCT project FROM memories WHERE type = ? ORDER BY project`, typ)
	if err != nil {
		return nil, fmt.Errorf("memory projects: %w", err)
	}
	return out, nil
}

// Stats 回傳記憶統計資訊。
func (d *DB) Stats() (*Stats, error) {
	s := &Stats{ByType: make(map[string]int)}
	_, err := collect(context.Background(), d, func(rows *sql.Rows, _ *struct{}) error {
		var typ, first, last string
		var n int
		if err := rows.Scan(&typ, &n, &first, &last); err != nil {
			return err
		}
		if s.Total == 0 || first < s.Earliest {
			s.Earliest = first
		}
		s.Latest = max(s.Latest, last)
		s.ByType[typ] = n
		s.Total += n
		return nil
	}, `SELECT type, COUNT(*), MIN(created), MAX(created) FROM memories GROUP BY type`)
	if err != nil {
		return nil, fmt.Errorf("stats: %w", err)
	}
	return s, nil
}

// ExportAll 匯出所有記憶。
func (d *DB) ExportAll() ([]Memory, error) {
	return d.List(ListOptions{})
}

// ImportBatch 批次匯入記憶，回傳成功筆數。
func (d *DB) ImportBatch(memories []Memory) (int, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("import begin: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO memories (type, content, tags, project, source) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, fmt.Errorf("import prepare: %w", err)
	}
	defer stmt.Close()
	for i, m := range memories {
		if _, err := stmt.Exec(m.Type, m.Content, m.Tags, m.Project, sourceOrUser(m.Source)); err != nil {
			return i, fmt.Errorf("import row: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("import commit: %w", err)
	}
	return len(memories), nil
}

// UsageCounter 以 llm_usage table 記錄每日 LLM 呼叫次數，實作 llm.Counter。
type UsageCounter struct{ db *sql.DB }

// LLMUsage 回傳綁定此 DB 的每日 LLM 呼叫計數器。
func (d *DB) LLMUsage() UsageCounter {
	return UsageCounter{db: d.db}
}

// Incr 把 day（YYYY-MM-DD）的呼叫次數原子地加一，回傳加完後的值。
func (c UsageCounter) Incr(day string) (n int, err error) {
	err = c.db.QueryRow(
		`INSERT INTO llm_usage (day, calls) VALUES (?, 1)
		 ON CONFLICT(day) DO UPDATE SET calls = calls + 1
		 RETURNING calls`, day).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("llm usage incr: %w", err)
	}
	return n, nil
}

// Calls 回傳 day 已用的呼叫次數，沒有紀錄為 0。
func (c UsageCounter) Calls(day string) (n int, err error) {
	err = c.db.QueryRow(`SELECT COALESCE(MAX(calls), 0) FROM llm_usage WHERE day = ?`, day).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("llm usage: %w", err)
	}
	return n, nil
}
