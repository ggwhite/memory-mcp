package db

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// ObNote 一份已索引的 Obsidian 筆記；Path 為相對 vault 的路徑（/ 分隔）。
type ObNote struct {
	Path  string
	Mtime int64
	Size  int64
	Title string
	Body  string
}

// ObNoteState 增量同步比對用的檔案狀態。
type ObNoteState struct {
	Mtime int64
	Size  int64
}

// ObHit 一筆筆記內文檢索結果。Score、Units 意義同 RecallResult；Snippet 只有 ObSearch 會填。
type ObHit struct {
	Path    string  `json:"path"`
	Score   float64 `json:"score,omitempty"`
	Units   int     `json:"units,omitempty"`
	Snippet string  `json:"snippet,omitempty"`
}

// ObRecallOptions 依單則訊息檢索筆記內文的參數；Prompt、Parts 意義同 RecallOptions。
type ObRecallOptions struct {
	Prompt  string
	Parts   []string
	Exclude map[string]bool // 已注入過或已由檔名命中的相對路徑
	Limit   int             // default 3
	// ExcludePrefixes 不回傳的資料夾前綴（同 MEMORY_MCP_OB_EXCLUDE）。
	ExcludePrefixes []string
	// SkipPath 回 true 的路徑不回傳（recall 用來略過泛用檔名）。
	SkipPath func(path string) bool
}

const (
	obRecallCandidates = 50
	// obSnippetRunes ob-search 片段長度；obSnippetLead 命中處前面保留的字數。
	obSnippetRunes = 80
	obSnippetLead  = 20
)

// UnderPrefix rel（/ 分隔）是否落在任一資料夾前綴內：以資料夾邊界比對、不分大小寫
// （macOS 檔案系統不分大小寫）。同步與查詢共用。
func UnderPrefix(rel string, prefixes []string) bool {
	r := strings.ToLower(rel) + "/"
	return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(r, strings.ToLower(p)+"/") })
}

// ObNoteStates 回傳所有已索引筆記的 mtime／size，供增量同步比對。
func (d *DB) ObNoteStates(ctx context.Context) (map[string]ObNoteState, error) {
	notes, err := collect(ctx, d, func(rows *sql.Rows, n *ObNote) error {
		return rows.Scan(&n.Path, &n.Mtime, &n.Size)
	}, `SELECT path, mtime, size FROM ob_notes`)
	if err != nil {
		return nil, fmt.Errorf("ob states: %w", err)
	}
	out := make(map[string]ObNoteState, len(notes))
	for _, n := range notes {
		out[n.Path] = ObNoteState{n.Mtime, n.Size}
	}
	return out, nil
}

// ApplyObNotes 在同一個 transaction 內 upsert 與刪除筆記；FTS 由 trigger 同步。
func (d *DB) ApplyObNotes(ctx context.Context, upserts []ObNote, deletes []string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ob apply: %w", err)
	}
	defer tx.Rollback()
	for _, n := range upserts {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ob_notes (path, mtime, size, title, body) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(path) DO UPDATE SET mtime = excluded.mtime, size = excluded.size,
				title = excluded.title, body = excluded.body`,
			n.Path, n.Mtime, n.Size, n.Title, n.Body); err != nil {
			return fmt.Errorf("ob upsert %s: %w", n.Path, err)
		}
	}
	for _, p := range deletes {
		if _, err := tx.ExecContext(ctx, `DELETE FROM ob_notes WHERE path = ?`, p); err != nil {
			return fmt.Errorf("ob delete %s: %w", p, err)
		}
	}
	return tx.Commit()
}

// RebuildObNotesFTS 依 ob_notes 重建全文索引（ob-index --full 用）。
func (d *DB) RebuildObNotesFTS(ctx context.Context) error {
	if _, err := d.db.ExecContext(ctx, `INSERT INTO ob_notes_fts(ob_notes_fts) VALUES ('rebuild')`); err != nil {
		return fmt.Errorf("ob rebuild fts: %w", err)
	}
	return nil
}

// ObRecall 以 recall 的切詞規則（trigram OR、bm25 加 2 字詞加分）檢索筆記內文，
// 只回過門檻的前 Limit 筆。不呼叫 embedding 服務；ctx 逾時會中斷查詢。
func (d *DB) ObRecall(ctx context.Context, opts ObRecallOptions) ([]ObHit, error) {
	m := newMatcher(opts.Prompt, opts.Parts)
	if m.query == "" {
		return nil, nil
	}
	cands, err := collect(ctx, d, func(rows *sql.Rows, h *ObHit) error {
		var title, body string
		var rank float64
		err := rows.Scan(&h.Path, &title, &body, &rank)
		if err != nil {
			return err
		}
		if UnderPrefix(h.Path, opts.ExcludePrefixes) || (opts.SkipPath != nil && opts.SkipPath(h.Path)) {
			return errSkip
		}
		h.Score, h.Units, err = m.score(rank, title, body)
		return err
	}, `SELECT n.path, n.title, n.body, f.rank FROM ob_notes_fts f JOIN ob_notes n ON n.id = f.rowid
		WHERE ob_notes_fts MATCH ? ORDER BY f.rank LIMIT ?`, m.query, obRecallCandidates+len(opts.Exclude))
	if err != nil {
		return nil, fmt.Errorf("ob recall: %w", err)
	}
	hits := slices.DeleteFunc(cands, func(h ObHit) bool { return opts.Exclude[h.Path] || !m.passes(h.Score, h.Units) })
	return best(hits, opts.Limit, func(h ObHit) float64 { return h.Score }), nil
}

// ObSearch 手動搜尋筆記內文：空白分隔的詞全部要出現（不分大小寫），3 字以上的詞走 FTS5
// trigram，較短的詞以子字串比對；回傳路徑與第一個命中處附近的片段。excludePrefixes 下的筆記不回傳。
func (d *DB) ObSearch(ctx context.Context, query string, limit int, excludePrefixes []string) ([]ObHit, error) {
	if limit <= 0 {
		limit = 5
	}
	words := strings.Fields(strings.ToLower(query))
	if len(words) == 0 {
		return nil, nil
	}
	var long, short []string
	for _, w := range words {
		if utf8.RuneCountInString(w) >= 3 {
			long = append(long, w)
		} else {
			short = append(short, w)
		}
	}
	from, args := `ob_notes n ORDER BY n.path`, []any(nil)
	if len(long) > 0 {
		from = `ob_notes_fts f JOIN ob_notes n ON n.id = f.rowid WHERE ob_notes_fts MATCH ? ORDER BY f.rank`
		args = []any{ftsPhrases(long, " ")}
	}
	found := 0
	out, err := collect(ctx, d, func(rows *sql.Rows, h *ObHit) error {
		if found == limit {
			return errStop
		}
		var title, body string
		if err := rows.Scan(&h.Path, &title, &body); err != nil {
			return err
		}
		hay := lower(title + "\n" + body)
		missing := func(w string) bool { return !strings.Contains(hay, w) }
		if UnderPrefix(h.Path, excludePrefixes) || slices.ContainsFunc(short, missing) {
			return errSkip
		}
		h.Snippet = obSnippet(body, words)
		found++
		return nil
	}, `SELECT n.path, n.title, n.body FROM `+from, args...)
	if err != nil {
		return nil, fmt.Errorf("ob search: %w", err)
	}
	return out, nil
}

// obSnippet 取 body 中第一個命中詞附近約 obSnippetRunes 字（空白壓成單一空格）；
// 內文沒有命中（例如只命中標題）時取開頭。
func obSnippet(body string, words []string) string {
	low := strings.ToLower(body)
	orig := []rune(body)
	if utf8.RuneCountInString(low) != len(orig) {
		orig = []rune(low)
	}
	first := -1 // 最前面的命中處，以 byte 計
	for _, w := range words {
		if i := strings.Index(low, w); i >= 0 && (first < 0 || i < first) {
			first = i
		}
	}
	start := max(utf8.RuneCountInString(low[:max(first, 0)])-obSnippetLead, 0)
	end := min(len(orig), start+obSnippetRunes)
	s := strings.Join(strings.Fields(string(orig[start:end])), " ")
	if start > 0 {
		s = "…" + s
	}
	if end < len(orig) {
		s += "…"
	}
	return s
}

// FormatObHits ob-search 的文字輸出：每筆兩行，路徑與縮排的片段。
func FormatObHits(hits []ObHit) string {
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(h.Path + "\n")
		if h.Snippet != "" {
			b.WriteString("  " + h.Snippet + "\n")
		}
	}
	return b.String()
}
