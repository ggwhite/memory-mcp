package db

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func obTestDB(t *testing.T) *DB {
	t.Helper()
	d, err := Open(filepath.Join(t.TempDir(), "ob.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func obPaths(hits []ObHit) []string {
	var out []string
	for _, h := range hits {
		out = append(out, h.Path)
	}
	return out
}

func TestApplyObNotesAndStates(t *testing.T) {
	d := obTestDB(t)
	ctx := context.Background()
	err := d.ApplyObNotes(ctx, []ObNote{
		{Path: "a.md", Mtime: 1, Size: 10, Title: "a", Body: "露營車改車的電力配置"},
		{Path: "b.md", Mtime: 2, Size: 20, Title: "b", Body: "咖哩的香料比例"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 更新 a、刪除 b：FTS 要跟著同步
	err = d.ApplyObNotes(ctx, []ObNote{{Path: "a.md", Mtime: 3, Size: 11, Title: "a", Body: "澆水與施肥的時程"}}, []string{"b.md"})
	if err != nil {
		t.Fatal(err)
	}
	states, err := d.ObNoteStates(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]ObNoteState{"a.md": {Mtime: 3, Size: 11}}; !reflect.DeepEqual(states, want) {
		t.Errorf("states = %v, want %v", states, want)
	}
	for q, want := range map[string][]string{"電力配置": nil, "香料比例": nil, "澆水與施肥": {"a.md"}} {
		hits, err := d.ObSearch(ctx, q, 5, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := obPaths(hits); !reflect.DeepEqual(got, want) {
			t.Errorf("ObSearch(%q) = %v, want %v", q, got, want)
		}
	}
}

func TestObRecall(t *testing.T) {
	d := obTestDB(t)
	ctx := context.Background()
	notes := []ObNote{
		{Path: "研究/營地.md", Title: "營地", Body: "這週整理了露營車改車的電力配置，太陽能板與鋰電池容量要一起算。"},
		{Path: "料理/香料.md", Title: "香料", Body: "咖哩的香料比例，電力無關。"},
		// 只命中一個常見 3 字片段：不該過門檻
		{Path: "雜記/一行.md", Title: "一行", Body: "隨手記：太陽能。"},
	}
	for i := 0; i < 50; i++ {
		notes = append(notes, ObNote{Path: "noise/" + strings.Repeat("x", i+1) + ".md", Title: "noise", Body: "無關的填充內容"})
	}
	if err := d.ApplyObNotes(ctx, notes, nil); err != nil {
		t.Fatal(err)
	}
	hits, err := d.ObRecall(ctx, ObRecallOptions{Prompt: "露營車的太陽能板跟鋰電池容量怎麼配"})
	if err != nil {
		t.Fatal(err)
	}
	if got := obPaths(hits); !reflect.DeepEqual(got, []string{"研究/營地.md"}) {
		t.Errorf("ObRecall = %v, want only 研究/營地.md", got)
	}
	// 弱命中（單一片段）不輸出
	hits, err = d.ObRecall(ctx, ObRecallOptions{Prompt: "今天想裝太陽能"})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Errorf("weak match should be rejected, got %v", obPaths(hits))
	}
	// 已排除的路徑不回傳
	hits, _ = d.ObRecall(ctx, ObRecallOptions{Prompt: "露營車的太陽能板跟鋰電池容量怎麼配", Exclude: map[string]bool{"研究/營地.md": true}})
	if len(hits) != 0 {
		t.Errorf("excluded path returned: %v", obPaths(hits))
	}
}

func TestObSearchSnippet(t *testing.T) {
	d := obTestDB(t)
	ctx := context.Background()
	body := strings.Repeat("前言段落。", 40) + "Obsidian Bases 可以把筆記變成表格檢視。" + strings.Repeat("後記。", 40)
	if err := d.ApplyObNotes(ctx, []ObNote{
		{Path: "研究/bases.md", Title: "bases", Body: body},
		{Path: "研究/other.md", Title: "other", Body: "完全無關"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	hits, err := d.ObSearch(ctx, "bases", 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Path != "研究/bases.md" {
		t.Fatalf("hits = %v", obPaths(hits))
	}
	s := hits[0].Snippet
	if !strings.Contains(s, "Obsidian Bases") || len([]rune(s)) > obSnippetRunes+2 {
		t.Errorf("snippet %q should contain the hit and be ≤ %d runes", s, obSnippetRunes)
	}
	// 2 字詞（trigram 無法 MATCH）改用子字串比對
	hits, err = d.ObSearch(ctx, "表格", 5, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || !strings.Contains(hits[0].Snippet, "表格") {
		t.Errorf("short query hits = %+v", hits)
	}
}

// 查詢時也套用排除前綴（資料夾邊界、不分大小寫）。
func TestObQueryExcludePrefixes(t *testing.T) {
	d := obTestDB(t)
	ctx := context.Background()
	body := "這週整理了露營車改車的電力配置，太陽能板與鋰電池容量要一起算。"
	notes := []ObNote{
		{Path: "Private/營地.md", Body: body},
		{Path: "PrivateX/營地.md", Body: body},
		{Path: "研究/營地.md", Body: body},
	}
	// 同內文的筆記有 3 份，雜訊要夠多 bm25 的 IDF 才接近真實 vault
	for i := 0; i < 1000; i++ {
		notes = append(notes, ObNote{Path: fmt.Sprintf("noise/%03d.md", i), Body: "無關的填充內容"})
	}
	if err := d.ApplyObNotes(ctx, notes, nil); err != nil {
		t.Fatal(err)
	}
	ex := []string{"private"}
	hits, err := d.ObRecall(ctx, ObRecallOptions{Prompt: "露營車的太陽能板跟鋰電池容量怎麼配", ExcludePrefixes: ex})
	if err != nil {
		t.Fatal(err)
	}
	if got := obPaths(hits); !reflect.DeepEqual(got, []string{"PrivateX/營地.md", "研究/營地.md"}) && !reflect.DeepEqual(got, []string{"研究/營地.md", "PrivateX/營地.md"}) {
		t.Errorf("ObRecall = %v", got)
	}
	hits, err = d.ObSearch(ctx, "太陽能板", 5, ex)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if strings.HasPrefix(h.Path, "Private/") {
			t.Errorf("ObSearch returned excluded %s", h.Path)
		}
	}
	if len(hits) != 2 {
		t.Errorf("ObSearch = %v", obPaths(hits))
	}
	// SkipPath 過濾（recall 用來略過泛用檔名）
	hits, _ = d.ObRecall(ctx, ObRecallOptions{Prompt: "露營車的太陽能板跟鋰電池容量怎麼配", SkipPath: func(p string) bool { return strings.HasPrefix(p, "研究/") || strings.HasPrefix(p, "Private") }})
	if len(hits) != 0 {
		t.Errorf("SkipPath not applied: %v", obPaths(hits))
	}
}
