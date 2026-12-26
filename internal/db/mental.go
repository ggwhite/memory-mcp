package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MentalModel 使用者對某個 project 長期關注的問題，由 LLM 根據記憶整理出答案（mental build）。
// Answer 為空表示尚未 build；BuiltFromMaxID 是 build 當下該 project 最大的記憶 id，用來判斷是否需要重建。
type MentalModel struct {
	ID             int64     `json:"id"`
	Project        string    `json:"project"`
	Question       string    `json:"question"`
	Answer         string    `json:"answer"`
	SourceIDs      []int64   `json:"source_ids"`
	BuiltFromMaxID int64     `json:"built_from_max_id"`
	Source         string    `json:"source"`
	Created        time.Time `json:"created"`
	Updated        time.Time `json:"updated"`
}

// MentalModelFilter ListMentalModels 的查詢條件；AllProjects 為 true 時忽略 Project。
type MentalModelFilter struct {
	Project     string
	AllProjects bool
}

// queryMentalModels 以 clause（WHERE／ORDER BY／LIMIT）查詢 mental models。
func (d *DB) queryMentalModels(clause string, args ...any) ([]MentalModel, error) {
	return collect(context.Background(), d, func(rows *sql.Rows, m *MentalModel) error {
		return rows.Scan(&m.ID, &m.Project, &m.Question, &m.Answer, idList{&m.SourceIDs}, &m.BuiltFromMaxID, &m.Source,
			stamp{&m.Created}, stamp{&m.Updated})
	}, `SELECT id, project, question, answer, source_ids, built_from_max_id, source, created, updated FROM mental_models`+clause, args...)
}

// AddMentalModel 為 project 新增一個待 build 的問題；project 與 question（Sanitize 後）都不可為空。
func (d *DB) AddMentalModel(project, question string) (id int64, err error) {
	if strings.TrimSpace(project) == "" {
		return 0, errors.New("add mental model: project is required")
	}
	question, _ = Sanitize(question)
	if question == "" {
		return 0, errors.New("add mental model: question is empty")
	}
	err = d.db.QueryRow(
		`INSERT INTO mental_models (project, question) VALUES (?, ?) RETURNING id`, project, question).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("add mental model: %w", err)
	}
	return id, nil
}

// ListMentalModels 依條件列出 mental models，依 project、id 排序。
func (d *DB) ListMentalModels(o MentalModelFilter) ([]MentalModel, error) {
	var f filter
	if !o.AllProjects {
		f.add("project = ?", o.Project)
	}
	out, err := d.queryMentalModels(f.where()+" ORDER BY project, id", f.args...)
	if err != nil {
		return nil, fmt.Errorf("list mental models: %w", err)
	}
	return out, nil
}

// SaveMentalModelAnswer 寫入 m.ID 的 build 結果（answer、source_ids、built_from_max_id、source）並更新 updated；
// Answer 先 Sanitize，SourceIDs 排序去重。該 id 不存在時回傳 error。
func (d *DB) SaveMentalModelAnswer(m MentalModel) error {
	answer, _ := Sanitize(m.Answer)
	data, err := json.Marshal(SortedIDs(m.SourceIDs))
	if err != nil {
		return fmt.Errorf("save mental model: %w", err)
	}
	return d.execOne("save mental model", fmt.Sprintf("m%d not found", m.ID),
		`UPDATE mental_models SET answer = ?, source_ids = ?, built_from_max_id = ?, source = ?, updated = `+nowSQL+` WHERE id = ?`,
		answer, string(data), m.BuiltFromMaxID, m.Source, m.ID)
}

// DeleteMentalModel 刪除一個 mental model（問題與答案都是衍生資料，不保留）。
func (d *DB) DeleteMentalModel(id int64) error {
	return d.execOne("delete mental model", fmt.Sprintf("m%d not found", id),
		`DELETE FROM mental_models WHERE id = ?`, id)
}

// mentalModelLines context 用的行：「**Q:** 問題」接著答案的每個非空行，各行依 n 裁切。
func mentalModelLines(ms []MentalModel, n int) []string {
	var lines []string
	for _, m := range ms {
		lines = append(lines, "**Q:** "+Snippet(m.Question, n))
		for l := range strings.Lines(m.Answer) {
			if strings.TrimSpace(l) != "" {
				lines = append(lines, Snippet(l, n))
			}
		}
	}
	return lines
}
