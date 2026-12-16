// Package obindex 把 Obsidian vault 筆記內文增量同步進 SQLite（ob_notes / ob_notes_fts），
// 給 recall --hook 與 ob-search 查內文用。
package obindex

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/obnote"
)

// ExcludeEnv 以逗號分隔、相對 vault 的資料夾前綴，這些資料夾不索引內文。
const ExcludeEnv = "MEMORY_MCP_OB_EXCLUDE"

const (
	// maxBodyBytes 每份筆記最多索引的位元組數。
	maxBodyBytes = 256 * 1024
	// batchSize 每個 transaction 寫入的筆數；逾時中斷時已提交的批次保留。
	batchSize = 100
	// flushTimeout ctx 已取消時寫入最後一批的獨立期限：已讀完的筆記不白讀，也不無限拖住 hook。
	flushTimeout = 500 * time.Millisecond
)

// skipStems 不索引內文的檔名（vault 索引頁與操作紀錄，內容是其他筆記的清單）。
var skipStems = map[string]bool{"index": true, "log": true}

// afterRead 每讀完一份筆記後呼叫；只給測試注入中途取消用。
var afterRead = func() {}

// Options 同步參數。
type Options struct {
	Full    bool     // 忽略 mtime/size，全部重讀並重建 FTS
	Exclude []string // 相對 vault 的資料夾前綴
}

// Stats 同步結果：Scanned 為納入索引範圍的 .md 數，Updated 為重讀寫入數，Deleted 為移除數。
type Stats struct {
	Scanned int
	Updated int
	Deleted int
	Elapsed time.Duration
}

// ExcludeFromEnv 讀 MEMORY_MCP_OB_EXCLUDE，去掉空白與頭尾斜線。
func ExcludeFromEnv() []string {
	return normalizeExclude(strings.Split(os.Getenv(ExcludeEnv), ","))
}

// normalizeExclude 去掉每個前綴的空白與頭尾斜線，丟掉空字串。
func normalizeExclude(prefixes []string) []string {
	var out []string
	for _, p := range prefixes {
		if p = strings.Trim(strings.TrimSpace(p), "/"); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// fileInfo 走訪到的筆記檔案狀態。
type fileInfo struct {
	rel   string
	path  string
	state db.ObNoteState
}

// Sync 增量同步：比對 mtime+size 只重讀變動的檔案，刪除已消失或被排除的筆記。
// ctx 逾時時已讀進批次的筆記以獨立的短期限寫入，回傳取消錯誤；走訪中有目錄或檔案讀不到
// （權限、iCloud 同步中）時照常更新，但這次不做任何刪除（無法判斷哪些檔案真的消失）。
func Sync(ctx context.Context, d *db.DB, root string, opts Options) (Stats, error) {
	start := time.Now()
	var st Stats
	files, complete, err := walk(ctx, root, normalizeExclude(opts.Exclude))
	if err != nil {
		return st, err
	}
	st.Scanned = len(files)
	known, err := d.ObNoteStates(ctx)
	if err != nil {
		return st, err
	}
	var batch []db.ObNote
	flush := func(ctx context.Context) error {
		if len(batch) == 0 {
			return nil
		}
		if err := d.ApplyObNotes(ctx, batch, nil); err != nil {
			return err
		}
		st.Updated += len(batch)
		batch = batch[:0]
		return nil
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		seen[f.rel] = true
		if old, ok := known[f.rel]; ok && !opts.Full && old == f.state {
			continue
		}
		if err := ctx.Err(); err != nil {
			fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
			defer cancel()
			return st, errors.Join(err, flush(fctx))
		}
		data, err := os.ReadFile(f.path)
		if err != nil {
			continue // iCloud 未下載的檔案等讀不到就略過
		}
		title, body := parseNote(f.rel, data)
		afterRead()
		batch = append(batch, db.ObNote{Path: f.rel, Mtime: f.state.Mtime, Size: f.state.Size, Title: title, Body: body})
		if len(batch) >= batchSize {
			if err := flush(ctx); err != nil {
				return st, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		// 最後一份讀完後才逾時：剩下的批次仍用獨立的短期 ctx 寫入，不白讀。
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTimeout)
		defer cancel()
		return st, errors.Join(err, flush(fctx))
	}
	if err := flush(ctx); err != nil {
		return st, err
	}
	if !complete {
		st.Elapsed = time.Since(start)
		return st, nil
	}
	var gone []string
	for p := range known {
		if !seen[p] {
			gone = append(gone, p)
		}
	}
	if len(gone) > 0 {
		if err := d.ApplyObNotes(ctx, nil, gone); err != nil {
			return st, err
		}
		st.Deleted = len(gone)
	}
	if opts.Full {
		if err := d.RebuildObNotesFTS(ctx); err != nil {
			return st, err
		}
	}
	st.Elapsed = time.Since(start)
	return st, nil
}

// walk 走訪 vault 內要索引內文的 .md：目錄略過規則同 obnote.Walk，另略過 index、log 與排除資料夾。
// complete 為 false 表示途中有目錄或檔案讀不到，呼叫端不可據此判斷檔案已刪除。
func walk(ctx context.Context, root string, exclude []string) (out []fileInfo, complete bool, err error) {
	complete = true
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if path == root {
				return err
			}
			complete = false
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if path == root {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if d.IsDir() {
			if obnote.SkipDir(name) || db.UnderPrefix(rel, exclude) {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.EqualFold(filepath.Ext(name), ".md") || db.UnderPrefix(rel, exclude) {
			return nil
		}
		if skipStems[strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))] {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			complete = false
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		out = append(out, fileInfo{rel: rel, path: path, state: db.ObNoteState{Mtime: info.ModTime().UnixNano(), Size: info.Size()}})
		return nil
	})
	return out, complete, err
}

// parseNote 去掉 YAML frontmatter，把其中 title、summary、tags 的值放在內文最前面以便搜尋；
// title 優先用 frontmatter，沒有則用檔名。內文超過 maxBodyBytes 時在字元邊界截斷。
func parseNote(rel string, data []byte) (title, body string) {
	text := strings.ToValidUTF8(string(data), "")
	text = strings.TrimPrefix(text, "\uFEFF")
	title = strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
	fm, rest, ok := splitFrontmatter(text)
	if ok {
		vals := frontmatterValues(fm)
		if t := vals["title"]; t != "" {
			title = t
		}
		var head []string
		for _, k := range []string{"title", "summary", "tags"} {
			if v := vals[k]; v != "" {
				head = append(head, v)
			}
		}
		text = rest
		if len(head) > 0 {
			text = strings.Join(head, "\n") + "\n\n" + rest
		}
	}
	return title, capBytes(text, maxBodyBytes)
}

// splitFrontmatter 文件以 --- 行開頭且有對應的結束 --- 行時，回傳兩者之間與之後的內容。
func splitFrontmatter(text string) (fm, rest string, ok bool) {
	t := strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(t, "---\n") {
		return "", text, false
	}
	body := t[len("---\n"):]
	if strings.HasPrefix(body, "---\n") {
		return "", body[len("---\n"):], true
	}
	i := strings.Index(body, "\n---\n")
	if i < 0 {
		if strings.HasSuffix(body, "\n---") {
			return body[:len(body)-len("\n---")], "", true
		}
		return "", text, false
	}
	return body[:i], body[i+len("\n---\n"):], true
}

// frontmatterValues 只取 title、summary、tags 三個鍵；支援 `k: v`、`k: [a, b]` 與 `k:` 後接 `- a` 清單。
func frontmatterValues(fm string) map[string]string {
	want := map[string]bool{"title": true, "summary": true, "tags": true}
	out := make(map[string]string)
	var cur string
	var list []string
	end := func() {
		if cur != "" && len(list) > 0 {
			out[cur] = strings.Join(list, " ")
		}
		cur, list = "", nil
	}
	for _, line := range strings.Split(fm, "\n") {
		trimmed := strings.TrimSpace(line)
		if cur != "" && strings.HasPrefix(trimmed, "- ") {
			list = append(list, unquote(strings.TrimSpace(trimmed[2:])))
			continue
		}
		if line != "" && line[0] != ' ' && line[0] != '\t' {
			end()
		}
		k, v, found := strings.Cut(line, ":")
		k = strings.TrimSpace(k)
		if !found || !want[k] || line[0] == ' ' {
			continue
		}
		v = strings.TrimSpace(v)
		if v == "" {
			cur = k
			continue
		}
		if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
			var items []string
			for _, it := range strings.Split(v[1:len(v)-1], ",") {
				if it = unquote(strings.TrimSpace(it)); it != "" {
					items = append(items, it)
				}
			}
			out[k] = strings.Join(items, " ")
			continue
		}
		out[k] = unquote(v)
	}
	end()
	return out
}

func unquote(s string) string {
	if len(s) >= 2 && (s[0] == '"' && s[len(s)-1] == '"' || s[0] == '\'' && s[len(s)-1] == '\'') {
		return s[1 : len(s)-1]
	}
	return s
}

// capBytes 截到最多 n 個位元組，不切斷多位元組字元。
func capBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
