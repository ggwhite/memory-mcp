package obindex

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
)

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func openDB(t *testing.T) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func indexed(t *testing.T, d *db.DB) []string {
	t.Helper()
	st, err := d.ObNoteStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for p := range st {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func TestSyncIncremental(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	ctx := context.Background()
	write(t, root, "研究/露營.md", "露營車改車筆記")
	write(t, root, "研究/todo.md", "泛用檔名也要索引內文")
	write(t, root, "index.md", "索引頁不索引")
	write(t, root, "wiki/log.md", "log 不索引")
	write(t, root, ".obsidian/x.md", "隱藏目錄")
	write(t, root, "assets/a.md", "assets")
	write(t, root, "raw/r.md", "raw")
	write(t, root, "財務/帳.md", "排除的資料夾")
	write(t, root, "研究/圖.png", "not md")

	opts := Options{Exclude: []string{"財務"}}
	st, err := Sync(ctx, d, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"研究/todo.md", "研究/露營.md"}
	if got := indexed(t, d); !reflect.DeepEqual(got, want) {
		t.Fatalf("indexed %v, want %v", got, want)
	}
	if st.Scanned != 2 || st.Updated != 2 || st.Deleted != 0 {
		t.Errorf("first sync stats %+v", st)
	}

	// 沒變動：不重讀
	if st, _ = Sync(ctx, d, root, opts); st.Updated != 0 || st.Deleted != 0 {
		t.Errorf("no-op sync stats %+v", st)
	}

	// 修改（size 變）、新增、刪除
	write(t, root, "研究/露營.md", "露營車改車筆記：加裝太陽能板")
	future := time.Now().Add(time.Hour)
	os.Chtimes(filepath.Join(root, "研究/露營.md"), future, future)
	write(t, root, "追劇/新劇.md", "新的一部劇")
	os.Remove(filepath.Join(root, "研究/todo.md"))
	st, err = Sync(ctx, d, root, opts)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 2 || st.Deleted != 1 {
		t.Errorf("change sync stats %+v", st)
	}
	if hits, _ := d.ObSearch(ctx, "太陽能板", 5, nil); len(hits) != 1 || hits[0].Path != "研究/露營.md" {
		t.Errorf("modified body not searchable: %+v", hits)
	}

	// 之前索引過、後來被排除的資料夾要移除
	st, err = Sync(ctx, d, root, Options{Exclude: []string{"研究/"}})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"財務/帳.md", "追劇/新劇.md"}
	if got := indexed(t, d); !reflect.DeepEqual(got, want) {
		t.Errorf("after exclude change indexed %v, want %v", got, want)
	}
	if st.Deleted != 1 {
		t.Errorf("exclude sync stats %+v", st)
	}

	// --full：全部重讀
	if st, _ = Sync(ctx, d, root, Options{Full: true}); st.Updated != 3 {
		t.Errorf("full sync stats %+v", st)
	}
}

func TestSyncCancelledKeepsRows(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	write(t, root, "a.md", "aaa")
	if _, err := Sync(context.Background(), d, root, Options{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Sync(ctx, d, root, Options{}); err == nil {
		t.Error("want error on cancelled ctx")
	}
	if got := indexed(t, d); !reflect.DeepEqual(got, []string{"a.md"}) {
		t.Errorf("cancelled sync must not delete rows, got %v", got)
	}
}

func TestParseNote(t *testing.T) {
	src := "---\ntitle: \"Obsidian Bases 研究\"\nsummary: 把筆記變成表格\ntags:\n  - obsidian\n  - bases\nstatus: draft\n---\n# 正文\n內容在這裡\n"
	title, body := parseNote("研究/bases.md", []byte(src))
	if title != "Obsidian Bases 研究" {
		t.Errorf("title = %q", title)
	}
	for _, want := range []string{"Obsidian Bases 研究", "把筆記變成表格", "obsidian", "bases", "# 正文\n內容在這裡"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %q", want, body)
		}
	}
	if strings.Contains(body, "status") || strings.Contains(body, "---") {
		t.Errorf("frontmatter not stripped: %q", body)
	}

	title, body = parseNote("a/無前言.md", []byte("tags: [a, b]\n正文"))
	if title != "無前言" || body != "tags: [a, b]\n正文" {
		t.Errorf("no frontmatter: title=%q body=%q", title, body)
	}

	_, body = parseNote("x.md", []byte("---\ntags: [alpha, \"beta\"]\n---\nbody"))
	if !strings.Contains(body, "alpha") || !strings.Contains(body, "beta") || strings.Contains(body, "[") {
		t.Errorf("inline tags: %q", body)
	}
}

func TestParseNoteCap(t *testing.T) {
	big := strings.Repeat("字", maxBodyBytes) // 3 bytes each
	_, body := parseNote("big.md", []byte(big))
	if len(body) > maxBodyBytes || !strings.HasPrefix(body, "字") || !strings.HasSuffix(body, "字") {
		t.Errorf("cap: len=%d", len(body))
	}
}

func TestExcludeFromEnv(t *testing.T) {
	t.Setenv(ExcludeEnv, " 財務, 家庭/ ,,/a/b ")
	if got, want := ExcludeFromEnv(), []string{"財務", "家庭", "a/b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// 1. 讀不到的目錄讓走訪不完整：這次同步不得刪除任何筆記。
func TestSyncUnreadableDirKeepsRows(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	ctx := context.Background()
	write(t, root, "研究/a.md", "aaa")
	write(t, root, "追劇/b.md", "bbb")
	if _, err := Sync(ctx, d, root, Options{}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "研究")
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	os.Remove(filepath.Join(root, "追劇/b.md")) // 真的消失的也要等下次完整走訪才刪
	st, err := Sync(ctx, d, root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if st.Deleted != 0 {
		t.Errorf("incomplete walk deleted %d rows", st.Deleted)
	}
	os.Chmod(dir, 0o755)
	if got := indexed(t, d); !reflect.DeepEqual(got, []string{"研究/a.md", "追劇/b.md"}) {
		t.Errorf("after unreadable dir indexed %v", got)
	}
	// 恢復後完整走訪：a 還在、b 被刪
	if st, _ = Sync(ctx, d, root, Options{}); st.Deleted != 1 {
		t.Errorf("complete walk stats %+v", st)
	}
	if got := indexed(t, d); !reflect.DeepEqual(got, []string{"研究/a.md"}) {
		t.Errorf("after restore indexed %v", got)
	}
}

// 2. 排除前綴不分大小寫。
func TestSyncExcludeCaseInsensitive(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	write(t, root, "Private/a.md", "aaa")
	write(t, root, "PrivateNotes/b.md", "bbb")
	if _, err := Sync(context.Background(), d, root, Options{Exclude: []string{"private"}}); err != nil {
		t.Fatal(err)
	}
	if got := indexed(t, d); !reflect.DeepEqual(got, []string{"PrivateNotes/b.md"}) {
		t.Errorf("indexed %v", got)
	}
}

// 3. ctx 在讀檔途中被取消：已讀進批次的筆記仍要寫入，並回傳取消錯誤。
func TestSyncCancelFlushesPendingBatch(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	write(t, root, "a.md", "aaa")
	write(t, root, "b.md", "bbb")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	afterRead = func() { cancel() }
	t.Cleanup(func() { afterRead = func() {} })
	st, err := Sync(ctx, d, root, Options{})
	if err == nil {
		t.Error("want cancel error")
	}
	if got := indexed(t, d); len(got) != 1 || st.Updated != 1 {
		t.Errorf("pending batch dropped: indexed %v stats %+v", got, st)
	}
}

// vault 可以寫成相對或沒整理過的路徑；索引到的相對路徑必須一樣，也不可把筆記當成已刪除。
func TestSyncRootSpellings(t *testing.T) {
	root := t.TempDir()
	d := openDB(t)
	write(t, root, "a.md", "root note")
	write(t, root, "sub/b.md", "nested note")
	t.Chdir(root)
	want := []string{"a.md", "sub/b.md"}
	for _, spelling := range []string{root, ".", "./", root + "/", root + "//", root + "/sub/..", "sub/.."} {
		st, err := Sync(context.Background(), d, spelling, Options{})
		if err != nil {
			t.Fatal(err)
		}
		if got := indexed(t, d); st.Deleted != 0 || !reflect.DeepEqual(got, want) {
			t.Errorf("root %q: deleted = %d, indexed = %v, want 0, %v", spelling, st.Deleted, got, want)
		}
	}
}
