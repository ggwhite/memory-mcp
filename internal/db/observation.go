package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Observation 由多筆近似重複的記憶（evidence）整併出的一句規則；active = false 表示已被使用者停用，
// 停用後證據記憶重新出現在 context。證據記憶本身永遠不刪除。
type Observation struct {
	ID           int64     `json:"id"`
	Project      string    `json:"project"`
	Type         string    `json:"type"`
	Content      string    `json:"content"`
	Evidence     []int64   `json:"evidence"`
	EvidenceHash string    `json:"evidence_hash"`
	ProofCount   int       `json:"proof_count"`
	Source       string    `json:"source"`
	Active       bool      `json:"active"`
	Created      time.Time `json:"created"`
	Updated      time.Time `json:"updated"`
}

// ObservationFilter ListObservations 的查詢條件；AllProjects 為 true 時忽略 Project，Type 空字串表示不限。
type ObservationFilter struct {
	Project         string
	AllProjects     bool
	Type            string
	IncludeInactive bool
}

// Candidate consolidate 的候選記憶，附上已儲存的向量（沒有則 Vector 為 nil）。
type Candidate struct {
	Memory
	Vector []float32
	Model  string
}

// EvidenceHash 回傳證據 id 集合的雜湊，與順序、重複無關；用來判斷整併結果是否有變。
func EvidenceHash(ids []int64) string {
	joined := strings.Trim(strings.ReplaceAll(fmt.Sprint(SortedIDs(ids)), " ", ","), "[]")
	sum := sha256.Sum256([]byte(joined))
	return hex.EncodeToString(sum[:])
}

// SortedIDs 合併各組 id，由小到大排序並去重。
func SortedIDs(groups ...[]int64) []int64 {
	out := slices.Concat(groups...)
	slices.Sort(out)
	return slices.Compact(out)
}

// queryObservations 以 clause（WHERE／ORDER BY／LIMIT）查詢 observations。
func (d *DB) queryObservations(clause string, args ...any) ([]Observation, error) {
	return collect(context.Background(), d, func(rows *sql.Rows, o *Observation) error {
		return rows.Scan(&o.ID, &o.Project, &o.Type, &o.Content, idList{&o.Evidence}, &o.EvidenceHash,
			&o.ProofCount, &o.Source, &o.Active, stamp{&o.Created}, stamp{&o.Updated})
	}, `SELECT id, project, type, content, evidence, evidence_hash, proof_count, source, active, created, updated FROM observations`+clause, args...)
}

// ListObservations 依條件列出 observations，依 project、id 排序；預設只列 active。
func (d *DB) ListObservations(o ObservationFilter) ([]Observation, error) {
	var f filter
	if !o.AllProjects {
		f.add("project = ?", o.Project)
	}
	f.addIf("type = ?", o.Type)
	if !o.IncludeInactive {
		f.add("active = 1")
	}
	out, err := d.queryObservations(f.where()+" ORDER BY project, id", f.args...)
	if err != nil {
		return nil, fmt.Errorf("list observations: %w", err)
	}
	return out, nil
}

// SaveObservations 在單一 transaction 內寫入 observations：ID 為 0 新增，否則更新該筆 active observation
// 的內容、證據與來源。Evidence 會排序去重，ProofCount 與 EvidenceHash 依 Evidence 重算，Content 先 Sanitize。
// 回傳每筆的 id（與輸入同順序）。
func (d *DB) SaveObservations(obs []Observation) ([]int64, error) {
	tx, err := d.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("save observations begin: %w", err)
	}
	defer tx.Rollback()
	ids := make([]int64, len(obs))
	for i, o := range obs {
		content, _ := Sanitize(o.Content)
		if content == "" {
			return nil, ErrEmptyAfterSanitize
		}
		evidence := SortedIDs(o.Evidence)
		data, _ := json.Marshal(evidence)
		args := []any{content, string(data), EvidenceHash(evidence), len(evidence), o.Source}
		op, query := "insert observation",
			`INSERT INTO observations (content, evidence, evidence_hash, proof_count, source, project, type) VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`
		if o.ID == 0 {
			args = append(args, o.Project, o.Type)
		} else {
			args = append(args, o.ID)
			op, query = fmt.Sprintf("update observation o%d", o.ID),
				`UPDATE observations SET content = ?, evidence = ?, evidence_hash = ?, proof_count = ?, source = ?, updated = `+nowSQL+`
				 WHERE id = ? AND active = 1 RETURNING id`
		}
		if err := tx.QueryRow(query, args...).Scan(&ids[i]); err == sql.ErrNoRows {
			return nil, fmt.Errorf("update observation: o%d not found or inactive", o.ID)
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("save observations commit: %w", err)
	}
	return ids, nil
}

// DeactivateObservation 停用一筆 active observation（active = 0），其證據記憶重新出現在 context。
func (d *DB) DeactivateObservation(id int64) error {
	return d.execOne("deactivate observation", fmt.Sprintf("o%d not found or already inactive", id),
		`UPDATE observations SET active = 0, updated = `+nowSQL+` WHERE id = ? AND active = 1`, id)
}

// ConsolidationCandidates 列出 (project, type) 的所有記憶與其已儲存向量，依 created、id 由舊到新。
func (d *DB) ConsolidationCandidates(project, typ string) ([]Candidate, error) {
	out, err := collect(context.Background(), d, func(rows *sql.Rows, c *Candidate) error {
		var vector []byte
		if err := scanMemoryAnd(rows, &c.Memory, &vector, &c.Model); err != nil {
			return err
		}
		if vector != nil {
			c.Vector = decodeVector(vector)
		}
		return nil
	}, `SELECT `+memoryCols+`, e.vector, COALESCE(e.model, '')
		FROM memories m LEFT JOIN memory_embeddings e ON e.memory_id = m.id
		WHERE m.project = ? AND m.type = ? ORDER BY m.created, m.id`, project, typ)
	if err != nil {
		return nil, fmt.Errorf("consolidation candidates: %w", err)
	}
	return out, nil
}
