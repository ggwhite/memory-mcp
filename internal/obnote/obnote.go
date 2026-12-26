// Package obnote 依訊息內容比對 Obsidian vault 的筆記檔名（不讀內容），給 recall --hook 用。
package obnote

import (
	"cmp"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/hook"
)

// RootEnv 覆寫 vault 根目錄（預設 ~/ob）。
const RootEnv = "MEMORY_MCP_OB"

const (
	cacheTTL = 60 * time.Second
	// 門檻用真實 vault 校準，寧可漏不可亂給：
	// 至少 3 個字元被 3 字以上的查詢詞覆蓋且覆蓋率 ≥ minStrongRatio，
	// 或整個名稱（≥4 字）幾乎都被查詢詞（含 2 字詞）覆蓋。
	minStrongRunes = 3
	minStrongRatio = 0.3
	minFullRunes   = 4
	minFullRatio   = 0.8
)

// skipDirs 走訪時整個略過的目錄名（另外 . 開頭的目錄一律略過）。
var skipDirs = map[string]bool{"assets": true, "raw": true}

// genericStems 泛用檔名，不拿來比對。
var genericStems = map[string]bool{
	"index": true, "log": true, "readme": true, "agents": true, "claude": true, "summary": true, "todo": true,
}

// Stem 路徑的檔名，去掉副檔名。
func Stem(path string) string {
	name := filepath.Base(path)
	return strings.TrimSuffix(name, filepath.Ext(name))
}

// GenericNote rel 的檔名是否為泛用檔名（index、readme、claude 等）；檔名比對與內文 recall 都略過這些筆記。
func GenericNote(rel string) bool {
	return genericStems[strings.ToLower(Stem(rel))]
}

// Entry 一份筆記：相對 vault 的路徑、檔名（不含 .md）、上層目錄名。
type Entry struct {
	Rel  string `json:"rel"`
	Stem string `json:"stem"`
	Dir  string `json:"dir"`
}

// Root 回傳 vault 實際路徑（已解 symlink）與輸出用的顯示前綴；vault 不存在時 ok=false。
func Root() (root, display string, ok bool) {
	home, _ := os.UserHomeDir()
	p, display := os.Getenv(RootEnv), os.Getenv(RootEnv)
	if p == "" {
		if home == "" {
			return "", "", false
		}
		p, display = filepath.Join(home, "ob"), "~/ob"
	}
	r, err := filepath.EvalSymlinks(hook.ExpandHome(p, home))
	if err != nil {
		return "", "", false
	}
	if fi, err := os.Stat(r); err != nil || !fi.IsDir() {
		return "", "", false
	}
	return r, strings.TrimSuffix(display, "/"), true
}

type cacheFile struct {
	Root      string  `json:"root"`
	RootMtime int64   `json:"root_mtime"`
	Built     int64   `json:"built"`
	Entries   []Entry `json:"entries"`
}

// CachePath 走訪結果快取檔位置。
func CachePath() string {
	return filepath.Join(os.TempDir(), "memory-mcp", "ob-index.json")
}

// Load 取得 vault 筆記清單：快取的 root 相同、root mtime 未變且未超過 60 秒就用快取，
// 否則（含快取壞掉）重新走訪並寫回快取。ctx 逾時會中斷走訪，不寫快取。
func Load(ctx context.Context, root string) ([]Entry, error) {
	fi, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	mtime := fi.ModTime().UnixNano()
	if data, err := os.ReadFile(CachePath()); err == nil {
		var c cacheFile
		if json.Unmarshal(data, &c) == nil && c.Root == root && c.RootMtime == mtime &&
			time.Since(time.Unix(0, c.Built)) < cacheTTL && c.Entries != nil {
			return c.Entries, nil
		}
	}
	entries, err := Walk(ctx, root)
	if err != nil {
		return nil, err
	}
	// 快取寫不進去只會讓下次重新走訪，不影響這次結果。
	saveCache(cacheFile{Root: root, RootMtime: mtime, Built: time.Now().UnixNano(), Entries: entries})
	return entries, nil
}

func saveCache(c cacheFile) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return hook.WriteFile(CachePath(), data)
}

// Walk 走訪 vault 內所有 .md，略過 . 開頭目錄、assets、raw 與泛用檔名。
func Walk(ctx context.Context, root string) ([]Entry, error) {
	entries := []Entry{}
	_, err := EachNote(ctx, root, nil, func(rel string, _ fs.DirEntry) bool {
		if GenericNote(rel) {
			return true
		}
		dir := filepath.Base(filepath.Dir(rel))
		if dir == "." {
			dir = ""
		}
		entries = append(entries, Entry{Rel: rel, Stem: Stem(rel), Dir: dir})
		return true
	})
	if err != nil && ctx.Err() != nil {
		return nil, err
	}
	return entries, nil
}

// EachNote 對 vault 內每個 .md 呼叫 visit，rel 為相對 root 的路徑（/ 分隔）；略過 . 開頭目錄、assets、raw
// 與落在 exclude 前綴內的路徑。complete 為 false 表示途中有目錄讀不到或 visit 回 false（檔案讀不到），
// 呼叫端不可據此判斷檔案已刪除。ctx 逾時或 root 讀不到時回錯誤。
func EachNote(ctx context.Context, root string, exclude []string,
	visit func(rel string, d fs.DirEntry) bool) (complete bool, err error) {
	complete = true
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if path == root {
			return err
		}
		// root 可能是 "."、含 ".." 或多餘的 "/"，不可直接用長度切 path。
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		switch {
		case err != nil:
			complete = false
			return fs.SkipDir
		case d.IsDir():
			if strings.HasPrefix(name, ".") || skipDirs[name] || db.UnderPrefix(rel, exclude) {
				return fs.SkipDir
			}
		case strings.EqualFold(filepath.Ext(name), ".md") && !db.UnderPrefix(rel, exclude):
			complete = visit(rel, d) && complete
		}
		return nil
	})
	return complete, err
}

// passes 名稱是否過門檻，回傳覆蓋率。
func passes(pt db.PromptTerms, name string) (bool, float64) {
	if name == "" {
		return false, 0
	}
	strong, all, n := pt.Coverage(name)
	ratio := float64(all) / float64(n)
	if strong >= minStrongRunes && float64(strong)/float64(n) >= minStrongRatio {
		return true, ratio
	}
	if n >= minFullRunes && ratio >= minFullRatio {
		return true, ratio
	}
	return false, 0
}

// Match 回傳檔名或上層目錄名過門檻的筆記，檔名命中排在目錄命中之前，同級依覆蓋率排序；
// exclude 為已注入過的相對路徑。
func Match(pt db.PromptTerms, entries []Entry, exclude map[string]bool, limit int) []Entry {
	if pt.Empty() {
		return nil
	}
	type scored struct {
		e     Entry
		score float64
	}
	var hits []scored
	for _, e := range entries {
		if exclude[e.Rel] {
			continue
		}
		if ok, r := passes(pt, e.Stem); ok {
			hits = append(hits, scored{e, 1 + r})
		} else if ok, r := passes(pt, e.Dir); ok {
			hits = append(hits, scored{e, r})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int {
		return cmp.Or(cmp.Compare(b.score, a.score), strings.Compare(a.e.Rel, b.e.Rel))
	})
	hits = hits[:min(limit, len(hits))]
	out := make([]Entry, len(hits))
	for i, h := range hits {
		out[i] = h.e
	}
	return out
}
