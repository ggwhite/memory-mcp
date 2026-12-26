package db

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/ggwhite/memory-mcp/internal/embed"
)

// embedTimeout 寫入或搜尋時等 embedding 服務的上限，逾時就只用 FTS5。
const embedTimeout = 3 * time.Second

// SetEmbedder 設定用於語意搜尋的 embedder；不設定（nil）則只使用 FTS5。
func (d *DB) SetEmbedder(e embed.Embedder) {
	d.embedder = e
}

// tryEmbed 嘗試計算並儲存一筆記憶的語意向量。embedder 未設定、呼叫逾時，或
// 寫入失敗都視為可忽略的降級情況（純 FTS5 仍可正常使用），只印警告、不回傳
// 錯誤給呼叫端。
func (d *DB) tryEmbed(id int64, content string) {
	if d.embedder == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), embedTimeout)
	defer cancel()
	vec, err := d.embedder.Embed(ctx, content)
	if err != nil {
		fmt.Fprintf(os.Stderr, "memory-mcp: embed skipped for #%d: %v\n", id, err)
		return
	}
	if err := d.upsertEmbedding(id, vec, d.embedder.Model()); err != nil {
		fmt.Fprintf(os.Stderr, "memory-mcp: embed store failed for #%d: %v\n", id, err)
	}
}

// upsertEmbedding 寫入或覆蓋一筆記憶的向量。
func (d *DB) upsertEmbedding(memoryID int64, vec []float32, model string) error {
	_, err := d.db.Exec(
		`INSERT INTO memory_embeddings (memory_id, vector, model) VALUES (?, ?, ?)
		 ON CONFLICT(memory_id) DO UPDATE SET vector = excluded.vector, model = excluded.model, created = `+nowSQL,
		memoryID, encodeVector(vec), model)
	return err
}

// ReindexStats 補算 embedding 的執行結果統計。
type ReindexStats struct {
	Total     int `json:"total"`
	Processed int `json:"processed"`
	Failed    int `json:"failed"`
	// FirstErr 第一筆失敗的原因，全部成功時為 nil。
	FirstErr error `json:"-"`
}

// Reindex 為缺少 embedding、或 embedding 使用舊模型的記憶補算向量。embedder
// 未設定時直接回傳全 0 統計，不視為錯誤。可重複執行，每次只處理缺漏或過期的部分。
func (d *DB) Reindex(ctx context.Context) (ReindexStats, error) {
	var stats ReindexStats
	if d.embedder == nil {
		return stats, nil
	}
	items, err := collect(ctx, d, scanMemory, selectMemory+` LEFT JOIN memory_embeddings e ON e.memory_id = m.id
		WHERE e.memory_id IS NULL OR e.model != ? ORDER BY m.id`, d.embedder.Model())
	if err != nil {
		return stats, fmt.Errorf("reindex query: %w", err)
	}
	stats.Total = len(items)
	for _, m := range items {
		vec, err := d.embedder.Embed(ctx, m.Content)
		if err == nil {
			err = d.upsertEmbedding(m.ID, vec, d.embedder.Model())
		}
		if err == nil {
			stats.Processed++
			continue
		}
		stats.Failed++
		if stats.FirstErr == nil {
			stats.FirstErr = fmt.Errorf("memory #%d: %w", m.ID, err)
		}
	}
	return stats, nil
}

// encodeVector 把 float32 向量編碼成 little-endian BLOB，供 SQLite 儲存。
func encodeVector(v []float32) []byte {
	buf := make([]byte, 0, len(v)*4)
	for _, f := range v {
		buf = binary.LittleEndian.AppendUint32(buf, math.Float32bits(f))
	}
	return buf
}

// decodeVector 把 BLOB 還原成 float32 向量。
func decodeVector(b []byte) []float32 {
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v
}

// embedding 一筆記憶的向量與其長度（預先算好，比對時不必重算）。
type embedding struct {
	id   int64
	vec  []float32
	norm float64
}

func newEmbedding(id int64, vec []float32) embedding {
	return embedding{id: id, vec: vec, norm: math.Sqrt(dot(vec, vec))}
}

func dot(a, b []float32) (sum float64) {
	b = b[:len(a)]
	for i, x := range a {
		sum += float64(x) * float64(b[i])
	}
	return sum
}

// cosine 計算兩個向量的餘弦相似度；任一向量為零向量時回傳 0。
// 若兩向量長度不同（例如換嵌入模型後、reindex 尚未完成時新舊維度的向量
// 同時存在），視為不相似並回傳 0，而非索引越界 panic。
func (e embedding) cosine(o embedding) float64 {
	if len(e.vec) != len(o.vec) || e.norm == 0 || o.norm == 0 {
		return 0
	}
	return dot(e.vec, o.vec) / (e.norm * o.norm)
}

func cosineSimilarity(a, b []float32) float64 {
	return newEmbedding(0, a).cosine(newEmbedding(0, b))
}

// CosineSimilarity 回傳兩個向量的餘弦相似度；維度不同或任一為零向量時回傳 0。
func CosineSimilarity(a, b []float32) float64 {
	return cosineSimilarity(a, b)
}

// vectorCache 把所有記憶向量留在記憶體，讓常駐 server 的搜尋不必每次重讀整張表。固定用同一條連線讀
// PRAGMA data_version：其他連線或 process 一有寫入，值就會變，這時才重新載入。
type vectorCache struct {
	mu      sync.Mutex
	conn    *sql.Conn
	version int64
	all     []embedding
}

func (c *vectorCache) load(ctx context.Context, d *DB) ([]embedding, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		conn, err := d.db.Conn(ctx)
		if err != nil {
			return nil, err
		}
		c.conn = conn
	}
	var version int64
	if err := c.conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return nil, err
	}
	if c.all != nil && version == c.version {
		return c.all, nil
	}
	rows, err := c.conn.QueryContext(ctx, `SELECT e.memory_id, e.vector FROM memory_embeddings e
		JOIN memories m ON m.id = e.memory_id ORDER BY e.memory_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []embedding{}
	for rows.Next() {
		var id int64
		var blob sql.RawBytes
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		all = append(all, newEmbedding(id, decodeVector(blob)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.all, c.version = all, version
	return all, nil
}

func (c *vectorCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

// vectorRank 計算 queryVec 與所有符合 f 的記憶向量的 cosine similarity，回傳依相似度由高到低
// 排序的記憶 ID。以目前的記憶量全部比對即可，不做提前截斷。
func (d *DB) vectorRank(ctx context.Context, queryVec []float32, f filter) ([]int64, error) {
	all, err := d.vectors.load(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("vector rank: %w", err)
	}
	if len(f.conds) > 0 {
		ids, err := collect(ctx, d, func(rows *sql.Rows, id *int64) error { return rows.Scan(id) }, `SELECT m.id FROM memories m`+f.where(), f.args...)
		if err != nil {
			return nil, fmt.Errorf("vector rank: %w", err)
		}
		allowed := make(map[int64]bool, len(ids))
		for _, id := range ids {
			allowed[id] = true
		}
		all = slices.DeleteFunc(slices.Clone(all), func(e embedding) bool { return !allowed[e.id] })
	}
	query := newEmbedding(0, queryVec)
	scores := make(map[int64]float64, len(all))
	ids := make([]int64, len(all))
	for i, e := range all {
		ids[i], scores[e.id] = e.id, query.cosine(e)
	}
	sortByScore(ids, scores)
	return ids, nil
}

// sortByScore 依分數由高到低排序，同分保留原順序。
func sortByScore(ids []int64, scores map[int64]float64) {
	slices.SortStableFunc(ids, func(a, b int64) int {
		switch sa, sb := scores[a], scores[b]; {
		case sa > sb:
			return -1
		case sa < sb:
			return 1
		}
		return 0
	})
}

// reciprocalRankFusion 合併兩組依名次排序的 ID 清單（各自第一名代表最相關），
// 用 RRF 公式 score = Σ 1/(rrfK + rank) 計算融合分數，回傳依分數由高到低排序
// 的 ID 清單。rrfK 是平滑常數（業界慣用值 60）。分數相同時保留 a 優先、原始
// 加入順序在後（stable sort）。
func reciprocalRankFusion(a, b []int64, rrfK float64) []int64 {
	scores := make(map[int64]float64)
	for _, ids := range [][]int64{a, b} {
		for i, id := range ids {
			scores[id] += 1.0 / (rrfK + float64(i+1))
		}
	}
	order := uniq(append(slices.Clone(a), b...))
	sortByScore(order, scores)
	return order
}
