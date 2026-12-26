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

// Embedding 向量與預先算好的長度，兩兩比對時不必重算。
type Embedding struct {
	vec  []float32
	norm float64
}

// NewEmbedding 包裝一個向量。
func NewEmbedding(vec []float32) Embedding {
	return Embedding{vec, math.Sqrt(dot(vec, vec))}
}

// dot 每次算四個元素、各自累加，讓 CPU 可以平行處理。
func dot(a, b []float32) float64 {
	var s0, s1, s2, s3 float64
	b = b[:len(a)]
	for len(a) >= 4 && len(b) >= 4 {
		s0 += float64(a[0]) * float64(b[0])
		s1 += float64(a[1]) * float64(b[1])
		s2 += float64(a[2]) * float64(b[2])
		s3 += float64(a[3]) * float64(b[3])
		a, b = a[4:], b[4:]
	}
	for i, x := range a {
		s0 += float64(x) * float64(b[i])
	}
	return s0 + s1 + s2 + s3
}

// Cosine 計算兩個向量的餘弦相似度；任一向量為零向量時回傳 0。
// 若兩向量長度不同（例如換嵌入模型後、reindex 尚未完成時新舊維度的向量
// 同時存在），視為不相似並回傳 0，而非索引越界 panic。
func (e Embedding) Cosine(o Embedding) float64 {
	if len(e.vec) != len(o.vec) || e.norm == 0 || o.norm == 0 {
		return 0
	}
	return dot(e.vec, o.vec) / (e.norm * o.norm)
}

// memoryVector 一筆記憶的向量。
type memoryVector struct {
	id int64
	Embedding
}

// vectorCache 把所有記憶向量留在記憶體，讓常駐 server 的搜尋不必每次重讀整張表。固定用同一條連線讀
// PRAGMA data_version：其他連線或 process 一有寫入，值就會變，這時才重新載入。
type vectorCache struct {
	mu      sync.Mutex
	conn    *sql.Conn
	version int64
	all     []memoryVector
}

func (c *vectorCache) load(ctx context.Context, d *DB) (all []memoryVector, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.conn == nil {
		if c.conn, err = d.db.Conn(ctx); err != nil {
			return nil, err
		}
	}
	defer func() {
		if err != nil { // 連線可能已經壞掉，下次重新取得
			c.drop()
		}
	}()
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
	all = []memoryVector{}
	for rows.Next() {
		var id int64
		var blob sql.RawBytes
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		all = append(all, memoryVector{id, NewEmbedding(decodeVector(blob))})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.all, c.version = all, version
	return all, nil
}

// drop 放掉連線與已載入的向量；呼叫端要先持有 mu。
func (c *vectorCache) drop() {
	if c.conn != nil {
		c.conn.Close()
	}
	c.conn, c.all = nil, nil
}

// vectorRank 計算 queryVec 與所有符合 f 的記憶向量的 cosine similarity，回傳依相似度由高到低
// 排序的記憶 ID。以目前的記憶量全部比對即可，不做提前截斷。
func (d *DB) vectorRank(queryVec []float32, f filter) ([]int64, error) {
	ctx := context.Background()
	all, err := d.vectors.load(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("vector rank: %w", err)
	}
	if len(f.conds) > 0 {
		ids, err := collect(ctx, d, func(rows *sql.Rows, id *int64) error {
			return rows.Scan(id)
		}, `SELECT m.id FROM memories m`+f.where(), f.args...)
		if err != nil {
			return nil, fmt.Errorf("vector rank: %w", err)
		}
		allowed := make(map[int64]bool, len(ids))
		for _, id := range ids {
			allowed[id] = true
		}
		all = slices.DeleteFunc(slices.Clone(all), func(e memoryVector) bool { return !allowed[e.id] })
	}
	query := NewEmbedding(queryVec)
	scores := make(map[int64]float64, len(all))
	ids := make([]int64, len(all))
	for i, e := range all {
		ids[i], scores[e.id] = e.id, query.Cosine(e.Embedding)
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
