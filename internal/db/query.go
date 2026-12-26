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

// timeLayout 資料庫內 created／updated 的格式（UTC），可直接用字串比較先後。
const timeLayout = "2006-01-02T15:04:05"

// stamp 把 timeLayout 字串欄位掃描成 time.Time；格式不對時留零值。
type stamp struct{ t *time.Time }

func (s stamp) Scan(v any) error {
	str, _ := v.(string)
	*s.t, _ = time.Parse(timeLayout, str)
	return nil
}

// idList 把 JSON 陣列欄位（[1,2]）掃描成 []int64。
type idList struct{ ids *[]int64 }

func (l idList) Scan(v any) error {
	str, _ := v.(string)
	return json.Unmarshal([]byte(str), l.ids)
}

// filter 累積 WHERE 條件與參數。
type filter struct {
	conds []string
	args  []any
}

func (f *filter) add(cond string, args ...any) {
	f.conds = append(f.conds, cond)
	f.args = append(f.args, args...)
}

// addIf val 非空字串時才加上條件。
func (f *filter) addIf(cond, val string) {
	if val != "" {
		f.add(cond, val)
	}
}

// where 回傳含 WHERE 的子句；沒有條件時回空字串。
func (f *filter) where() string {
	if len(f.conds) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(f.conds, " AND ")
}

// errStop 讓 collect 的 scan 提早結束讀取，已收集的列照常回傳。
var errStop = errors.New("stop")

// errSkip 讓 collect 略過這一列。
var errSkip = errors.New("skip")

// collect 執行查詢，以 scan 把每一列轉成 T；沒有任何列時回 nil。
func collect[T any](ctx context.Context, d *DB, scan func(*sql.Rows, *T) error, query string, args ...any) ([]T, error) {
	rows, err := d.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var v T
		switch err := scan(rows, &v); err {
		case nil:
			out = append(out, v)
		case errSkip:
		case errStop:
			return out, nil
		default:
			return nil, err
		}
	}
	return out, rows.Err()
}

func scanString(rows *sql.Rows, s *string) error {
	return rows.Scan(s)
}

// execOne 執行應該剛好影響一筆的寫入；沒有影響任何列時回 "op: notFound"。
func (d *DB) execOne(op, notFound, query string, args ...any) error {
	res, err := d.db.Exec(query, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%s: %s", op, notFound)
	}
	return nil
}
