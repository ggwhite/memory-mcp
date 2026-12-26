package db

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SearchOptions 搜索查詢參數。
type SearchOptions struct {
	Query string
	Type  string
	// Project 有值時只搜該 project 的記憶；空字串表示不限。
	Project string
	Limit   int // default 5
	// Since、Until 依 created 過濾；支援相對（7d、24h、2w）與絕對
	// YYYY-MM-DD，Until 的絕對日期含當天整天。空字串表示不限。
	Since string
	Until string
}

// SearchResult 搜索結果，包含 FTS5 排名分數。混合搜尋（embedder 已設定）開
// 啟時，Rank 只在該筆同時是 FTS5 命中時有意義；純語意命中的筆數 Rank 為 0。
type SearchResult struct {
	Memory
	Rank float64 `json:"rank"`
}

// parseTimeBound 把 Since / Until 字串轉成可與 created 欄位（UTC，timeLayout）
// 直接字串比較的邊界。相對格式為 <正整數>(h|d|w)，以 now 往前推；絕對格式為
// YYYY-MM-DD，Since 取當天 00:00:00、Until 取當天 23:59:59（含當天整天）。
// 空字串回傳空邊界（不限）；格式錯誤回傳 error。
func parseTimeBound(s string, until bool, now time.Time) (string, error) {
	if s == "" {
		return "", nil
	}
	name := "since"
	if until {
		name = "until"
	}
	if day, err := time.Parse(time.DateOnly, s); err == nil {
		if until {
			day = day.Add(24*time.Hour - time.Second)
		}
		return day.Format(timeLayout), nil
	}
	unit := map[byte]time.Duration{'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[s[len(s)-1]]
	if n, err := strconv.Atoi(s[:len(s)-1]); err == nil && n > 0 && unit > 0 {
		return now.UTC().Add(-time.Duration(n) * unit).Format(timeLayout), nil
	}
	return "", fmt.Errorf("invalid %s %q, expected Nh/Nd/Nw or YYYY-MM-DD", name, s)
}

const (
	// rrfK 是 Reciprocal Rank Fusion 的平滑常數，業界慣用值。
	rrfK = 60
	// 融合用的 FTS5 候選池要比輸出的 limit 深：向量端是全量排名，若 FTS5 端只給 limit 筆，
	// 名次恰好落在 limit 之外、但也命中關鍵字的強語意結果就拿不到 FTS5 名次分數。
	ftsCandidatePoolMultiplier = 4
	ftsCandidatePoolMin        = 20
)

// Search 混合 FTS5 全文搜索與語意向量搜索（embedder 已設定時），用
// Reciprocal Rank Fusion 合併排序；embedder 未設定或呼叫失敗時自動降級為
// 純 FTS5 結果。
func (d *DB) Search(opts SearchOptions) ([]SearchResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 5
	}
	match := ftsQuery(opts.Query)
	if match == "" {
		return nil, nil
	}
	now := time.Now()
	since, err := parseTimeBound(opts.Since, false, now)
	if err != nil {
		return nil, err
	}
	until, err := parseTimeBound(opts.Until, true, now)
	if err != nil {
		return nil, err
	}
	var f filter
	f.addIf("m.type = ?", opts.Type)
	f.addIf("m.project = ?", opts.Project)
	f.addIf("m.created >= ?", since)
	f.addIf("m.created <= ?", until)

	pool := limit
	if d.embedder != nil {
		// limit 本身也要比，避免極大的 limit 相乘溢位後反而變小。
		pool = max(limit, limit*ftsCandidatePoolMultiplier, ftsCandidatePoolMin)
	}
	hits, err := d.ftsSearch(match, f, pool)
	if err != nil {
		return nil, err
	}
	plain := hits[:min(limit, len(hits))]
	if d.embedder == nil {
		return plain, nil
	}
	queryVec, err := d.embedQuery(opts.Query)
	if err != nil {
		return plain, nil
	}
	vectorIDs, err := d.vectorRank(queryVec, f)
	if err != nil || len(vectorIDs) == 0 {
		return plain, nil
	}
	return d.fuse(hits, vectorIDs, limit)
}

// embedQuery 的期限只管 embedding 請求，不含之後的向量排名。
func (d *DB) embedQuery(query string) ([]float32, error) {
	ctx, cancel := context.WithTimeout(context.Background(), embedTimeout)
	defer cancel()
	return d.embedder.Embed(ctx, query)
}

// ftsSearch 使用 FTS5 全文搜索記憶，依相關度排序。
func (d *DB) ftsSearch(match string, f filter, limit int) ([]SearchResult, error) {
	q := filter{conds: []string{"memories_fts MATCH ?"}, args: []any{match}}
	q.add(strings.Join(append([]string{"1"}, f.conds...), " AND "), f.args...)
	out, err := collect(context.Background(), d, func(rows *sql.Rows, r *SearchResult) error {
		return scanMemoryAnd(rows, &r.Memory, &r.Rank)
	}, `SELECT `+memoryCols+`, f.rank FROM memories_fts f JOIN memories m ON m.id = f.rowid`+
		q.where()+` ORDER BY f.rank LIMIT ?`, append(q.args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	return out, nil
}

// fuse 融合全文與語意兩組名次，取前 limit 筆；只有語意命中的才需要另外查內容。
func (d *DB) fuse(hits []SearchResult, vectorIDs []int64, limit int) ([]SearchResult, error) {
	byID := make(map[int64]SearchResult, len(hits))
	ftsIDs := make([]int64, len(hits))
	for i, r := range hits {
		ftsIDs[i], byID[r.ID] = r.ID, r
	}
	fused := reciprocalRankFusion(ftsIDs, vectorIDs, rrfK)
	fused = fused[:min(limit, len(fused))]
	semantic, err := d.GetMany(fused)
	if err != nil {
		return nil, err
	}
	out := make([]SearchResult, 0, len(fused))
	for _, m := range semantic { // GetMany 保留順序，並略過剛好被刪除的記憶
		r, ok := byID[m.ID]
		if !ok {
			r.Memory = m
		}
		out = append(out, r)
	}
	return out, nil
}

// ftsQuery 把使用者輸入依空白切成 token，每個 token 包成 FTS5 phrase（內含
// 的 `"` 跳脫成 `""`），讓 `-`、`:`、`*`、括號與 AND/OR/NOT/NEAR 等都當字面
// 比對，不被解析成 FTS5 查詢語法。phrase 之間以空白相接，維持 FTS5 隱含 AND
// 的多關鍵字語意。輸入沒有任何 token 時回傳空字串。
func ftsQuery(input string) string {
	return ftsPhrases(strings.Fields(input), " ")
}

func ftsPhrases(words []string, sep string) string {
	phrases := make([]string, len(words))
	for i, w := range words {
		phrases[i] = `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
	}
	return strings.Join(phrases, sep)
}
