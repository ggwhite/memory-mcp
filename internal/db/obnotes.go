package db

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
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
	// 門檻用真實 vault 校準，寧可漏不可亂給；意義同 recallMinScore 等。
	obRecallMinScore = 10.0
	obRecallMinUnits = 2
	obRecallMinRatio = 0.6
	// obSnippetRunes ob-search 片段長度；obSnippetLead 命中處前面保留的字數。
	obSnippetRunes = 80
	obSnippetLead  = 20
)

// UnderPrefix rel（/ 分隔）是否落在任一資料夾前綴內：以資料夾邊界比對、不分大小寫
// （macOS 檔案系統不分大小寫）。同步與查詢共用。
func UnderPrefix(rel string, prefixes []string) bool {
	r := strings.ToLower(rel)
	for _, p := range prefixes {
		p = strings.ToLower(p)
		if r == p || strings.HasPrefix(r, p+"/") {
			return true
		}
	}
	return false
}

// ObNoteStates 回傳所有已索引筆記的 mtime／size，供增量同步比對。
func (d *DB) ObNoteStates(ctx context.Context) (map[string]ObNoteState, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT path, mtime, size FROM ob_notes`)
	if err != nil {
		return nil, fmt.Errorf("ob states: %w", err)
	}
	defer rows.Close()
	out := make(map[string]ObNoteState)
	for rows.Next() {
		var p string
		var s ObNoteState
		if err := rows.Scan(&p, &s.Mtime, &s.Size); err != nil {
			return nil, fmt.Errorf("ob states scan: %w", err)
		}
		out[p] = s
	}
	return out, rows.Err()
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
	terms := recallTermsFor(opts.Prompt, opts.Parts)
	if len(terms) == 0 {
		return nil, nil
	}
	phrases := make([]string, len(terms))
	for i, t := range terms {
		phrases[i] = ftsQuery(t)
	}
	rows, err := d.db.QueryContext(ctx, `
		SELECT n.path, n.title, n.body, f.rank
		FROM ob_notes_fts f
		JOIN ob_notes n ON n.id = f.rowid
		WHERE ob_notes_fts MATCH ?
		ORDER BY f.rank LIMIT ?`,
		strings.Join(phrases, " OR "), obRecallCandidates+len(opts.Exclude))
	if err != nil {
		return nil, fmt.Errorf("ob recall: %w", err)
	}
	defer rows.Close()

	segs := recallSegments(opts.Prompt)
	best := newRankCutoff(segs, obRecallMinScore, obRecallMinRatio)
	var cands []ObHit
	for rows.Next() {
		var h ObHit
		var title, body string
		var rank float64
		if err := rows.Scan(&h.Path, &title, &body, &rank); err != nil {
			return nil, fmt.Errorf("ob recall scan: %w", err)
		}
		if UnderPrefix(h.Path, opts.ExcludePrefixes) || (opts.SkipPath != nil && opts.SkipPath(h.Path)) {
			continue
		}
		if best.done(-rank) {
			break
		}
		var bonus float64
		h.Units, bonus = scoreUnits(segs, strings.ToLower(title+"\n"+body))
		h.Score = -rank + bonus
		best.top = max(best.top, h.Score)
		cands = append(cands, h)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return obRecallFilter(cands, opts), nil
}

// obRecallFilter 套門檻、排除已注入路徑並依分數取前 Limit 筆；比例門檻以排除前的最高分為基準。
func obRecallFilter(cands []ObHit, opts ObRecallOptions) []ObHit {
	limit := opts.Limit
	if limit <= 0 {
		limit = recallDefaultLimit
	}
	var top float64
	for _, c := range cands {
		top = max(top, c.Score)
	}
	var out []ObHit
	for _, c := range cands {
		if opts.Exclude[c.Path] {
			continue
		}
		if c.Score >= obRecallMinScore && c.Units >= obRecallMinUnits && c.Score >= top*obRecallMinRatio {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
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
	var rows *sql.Rows
	var err error
	if len(long) > 0 {
		rows, err = d.db.QueryContext(ctx, `
			SELECT n.path, n.title, n.body
			FROM ob_notes_fts f
			JOIN ob_notes n ON n.id = f.rowid
			WHERE ob_notes_fts MATCH ?
			ORDER BY f.rank`, ftsQuery(strings.Join(long, " ")))
	} else {
		rows, err = d.db.QueryContext(ctx, `SELECT path, title, body FROM ob_notes ORDER BY path`)
	}
	if err != nil {
		return nil, fmt.Errorf("ob search: %w", err)
	}
	defer rows.Close()

	var out []ObHit
	for rows.Next() && len(out) < limit {
		var path, title, body string
		if err := rows.Scan(&path, &title, &body); err != nil {
			return nil, fmt.Errorf("ob search scan: %w", err)
		}
		hay := strings.ToLower(title + "\n" + body)
		if UnderPrefix(path, excludePrefixes) || !containsAll(hay, short) {
			continue
		}
		out = append(out, ObHit{Path: path, Snippet: obSnippet(body, words)})
	}
	return out, rows.Err()
}

func containsAll(hay string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}

// obSnippet 取 body 中第一個命中詞附近約 obSnippetRunes 字（空白壓成單一空格）；
// 內文沒有命中（例如只命中標題）時取開頭。
func obSnippet(body string, words []string) string {
	orig := []rune(body)
	low := []rune(strings.ToLower(body))
	if len(low) != len(orig) {
		orig = low
	}
	lowStr := string(low)
	pos := -1
	for _, w := range words {
		if i := strings.Index(lowStr, w); i >= 0 {
			if p := utf8.RuneCountInString(lowStr[:i]); pos < 0 || p < pos {
				pos = p
			}
		}
	}
	start := 0
	if pos > obSnippetLead {
		start = pos - obSnippetLead
	}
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
