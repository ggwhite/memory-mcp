package db

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// topicEmbedder 含「貓」的文字與其他文字方向垂直。
type topicEmbedder struct{}

func (topicEmbedder) Model() string { return "topic" }

func (topicEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if strings.Contains(text, "貓") {
		return []float32{1, 0}, nil
	}
	return []float32{0, 1}, nil
}

// 向量留在記憶體時，搜尋仍要看到同一個 process 與其他 process 的新增、修改、刪除。
func TestVectorCacheFollowsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	open := func() *DB {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		d.SetEmbedder(topicEmbedder{})
		return d
	}
	server, other := open(), open()
	first := func() string {
		t.Helper()
		res, err := server.Search(SearchOptions{Query: "貓咪", Limit: 1}) // 2 字查不到 FTS5，只能靠向量
		if err != nil {
			t.Fatal(err)
		}
		if len(res) == 0 {
			return ""
		}
		return res[0].Content
	}
	server.Store(&Memory{Type: "til", Content: "sqlite 設定"})
	if got := first(); got != "sqlite 設定" {
		t.Fatalf("before = %q", got)
	}
	id, _ := other.Store(&Memory{Type: "til", Content: "養貓筆記"})
	if got := first(); got != "養貓筆記" {
		t.Errorf("after store by another connection = %q", got)
	}
	other.Update(id, "養狗筆記")
	if got := first(); got != "sqlite 設定" {
		t.Errorf("after update by another connection = %q", got)
	}
	id, _ = server.Store(&Memory{Type: "til", Content: "貓砂品牌"})
	if got := first(); got != "貓砂品牌" {
		t.Errorf("after own store = %q", got)
	}
	server.Delete(id)
	if got := first(); got != "sqlite 設定" {
		t.Errorf("after own delete = %q", got)
	}
}

func TestVectorCacheConcurrentUse(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetEmbedder(topicEmbedder{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if _, err := d.Store(&Memory{Type: "til", Content: fmt.Sprintf("貓 %d", i)}); err != nil {
				t.Error(err)
			}
			if res, err := d.Search(SearchOptions{Query: "貓咪"}); err != nil || len(res) == 0 {
				t.Errorf("search = %d results, %v", len(res), err)
			}
		})
	}
	wg.Wait()
}

// 多個 process 同時寫入時要排隊等寫鎖，不可立刻回 SQLITE_BUSY。
func TestConcurrentWritersWait(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	var wg sync.WaitGroup
	for i := range 6 {
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		wg.Go(func() {
			for k := range 10 {
				id, err := d.Store(&Memory{Type: "til", Content: fmt.Sprintf("a %d %d", i, k)})
				if err == nil {
					_, err = d.Store(&Memory{Type: "til", Content: fmt.Sprintf("b %d %d", i, k), Supersedes: []int64{id}})
				}
				if err == nil {
					err = d.ApplyObNotes(context.Background(), []ObNote{{Path: fmt.Sprintf("%d.md", i), Body: "x"}}, nil)
				}
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
}
