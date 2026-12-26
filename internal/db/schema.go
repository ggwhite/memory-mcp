package db

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
)

// nowSQL 目前時間，格式同 timeLayout。
const nowSQL = `strftime('%Y-%m-%dT%H:%M:%S','now')`

var schema = `
CREATE TABLE IF NOT EXISTS memories (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    type     TEXT NOT NULL CHECK(type IN ('feedback','til','summary','knowledge')),
    content  TEXT NOT NULL,
    tags     TEXT NOT NULL DEFAULT '',
    project  TEXT NOT NULL DEFAULT '',
    created  TEXT NOT NULL DEFAULT (` + nowSQL + `),
    updated  TEXT NOT NULL DEFAULT (` + nowSQL + `),
    source   TEXT NOT NULL DEFAULT 'user'
);
-- list 與 context 都依 created 取最新幾筆；沒有索引時每次都要讀完整張表的全文。
CREATE INDEX IF NOT EXISTS memories_created ON memories(created);
CREATE INDEX IF NOT EXISTS memories_project_type_created ON memories(project, type, created);

CREATE TABLE IF NOT EXISTS memory_embeddings (
    memory_id INTEGER PRIMARY KEY REFERENCES memories(id) ON DELETE CASCADE,
    vector    BLOB NOT NULL,
    model     TEXT NOT NULL,
    created   TEXT NOT NULL DEFAULT (` + nowSQL + `)
);

CREATE TABLE IF NOT EXISTS llm_usage (
    day   TEXT PRIMARY KEY,
    calls INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS observations (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    project       TEXT NOT NULL DEFAULT '',
    type          TEXT NOT NULL DEFAULT 'feedback',
    content       TEXT NOT NULL,
    evidence      TEXT NOT NULL DEFAULT '[]',
    evidence_hash TEXT NOT NULL DEFAULT '',
    proof_count   INTEGER NOT NULL DEFAULT 0,
    source        TEXT NOT NULL DEFAULT 'heuristic',
    active        INTEGER NOT NULL DEFAULT 1,
    created       TEXT NOT NULL DEFAULT (` + nowSQL + `),
    updated       TEXT NOT NULL DEFAULT (` + nowSQL + `)
);
CREATE INDEX IF NOT EXISTS observations_project_active ON observations(project, active);

CREATE TABLE IF NOT EXISTS mental_models (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    project           TEXT NOT NULL,
    question          TEXT NOT NULL,
    answer            TEXT NOT NULL DEFAULT '',
    source_ids        TEXT NOT NULL DEFAULT '[]',
    built_from_max_id INTEGER NOT NULL DEFAULT 0,
    source            TEXT NOT NULL DEFAULT '',
    created           TEXT NOT NULL DEFAULT (` + nowSQL + `),
    updated           TEXT NOT NULL DEFAULT (` + nowSQL + `)
);
CREATE INDEX IF NOT EXISTS mental_models_project ON mental_models(project);

CREATE TABLE IF NOT EXISTS ob_notes (
    id    INTEGER PRIMARY KEY AUTOINCREMENT,
    path  TEXT NOT NULL UNIQUE,
    mtime INTEGER NOT NULL DEFAULT 0,
    size  INTEGER NOT NULL DEFAULT 0,
    title TEXT NOT NULL DEFAULT '',
    body  TEXT NOT NULL DEFAULT ''
);
` + ftsSchema("memories", "content", "tags", "project") + ftsSchema("ob_notes", "title", "body")

// ftsSchema 產生 table 的全文索引 <table>_fts，以及讓索引跟著 table 變動的三個 trigger。
func ftsSchema(table string, cols ...string) string {
	return strings.NewReplacer("{t}", table, "{cols}", strings.Join(cols, ", "),
		"{old}", "old."+strings.Join(cols, ", old."), "{new}", "new."+strings.Join(cols, ", new.")).Replace(`
CREATE VIRTUAL TABLE IF NOT EXISTS {t}_fts USING fts5(
    {cols},
    content={t}, content_rowid=id,
    tokenize='trigram'
);
CREATE TRIGGER IF NOT EXISTS {t}_ai AFTER INSERT ON {t} BEGIN
    INSERT INTO {t}_fts(rowid, {cols}) VALUES (new.id, {new});
END;
CREATE TRIGGER IF NOT EXISTS {t}_ad AFTER DELETE ON {t} BEGIN
    INSERT INTO {t}_fts({t}_fts, rowid, {cols}) VALUES ('delete', old.id, {old});
END;
CREATE TRIGGER IF NOT EXISTS {t}_au AFTER UPDATE ON {t} BEGIN
    INSERT INTO {t}_fts({t}_fts, rowid, {cols}) VALUES ('delete', old.id, {old});
    INSERT INTO {t}_fts(rowid, {cols}) VALUES (new.id, {new});
END;
`)
}

// schemaObjects schema 建立的所有 table、index、trigger 名稱。
var schemaObjects = regexp.MustCompile(`IF NOT EXISTS (\w+)`)

// current 以唯讀查詢檢查 schema 是否已完整，完整就不必取得寫鎖：hook 只有 300 ms，不能等其他 session 寫完。
func current(ctx context.Context, sqlDB *sql.DB) bool {
	args := []any{}
	for _, m := range schemaObjects.FindAllStringSubmatch(schema, -1) {
		args = append(args, m[1])
	}
	var n int
	err := sqlDB.QueryRowContext(ctx, `SELECT COUNT(*) + (SELECT COUNT(*) FROM pragma_table_info('memories') WHERE name = 'source')
		FROM sqlite_master WHERE name IN (?`+strings.Repeat(",?", len(args)-1)+`)`, args...).Scan(&n)
	return err == nil && n == len(args)+1
}

// migrate 建 schema 並補舊 DB 缺的欄位。整段包在 BEGIN IMMEDIATE：多個 process 同時開啟時，
// 先取得寫鎖者執行，其他的依 busy_timeout 排隊；沒有它，讀鎖升級寫鎖的衝突會立刻回 SQLITE_BUSY。
func migrate(sqlDB *sql.DB) error {
	ctx := context.Background()
	if current(ctx, sqlDB) {
		return nil
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	end := "COMMIT"
	if _, err = conn.ExecContext(ctx, schema); err == nil {
		err = alterAddColumn(conn, "memories", "source", `TEXT NOT NULL DEFAULT 'user'`)
	}
	if err != nil {
		end = "ROLLBACK"
	}
	_, endErr := conn.ExecContext(ctx, end)
	return cmp.Or(err, endErr)
}

// alterAddColumn 舊 DB 的 table 缺少 column 時補上，既有資料列取得 DEFAULT 值。檢查與 ALTER 之間
// 可能被別的 process 搶先補上而得到 duplicate column，所以失敗後重查，欄位已存在就視為成功。
func alterAddColumn(q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, table, column, def string) error {
	ctx := context.Background()
	exists := func() bool {
		var n int
		q.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n)
		return n > 0
	}
	if exists() {
		return nil
	}
	_, err := q.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, column, def))
	if err != nil && !exists() {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}
