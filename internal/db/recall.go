package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// RecallOptions 依單則訊息內容檢索相關記憶的參數。
type RecallOptions struct {
	Prompt          string
	Parts           []string       // Prompt 是截斷後的頭尾拼接時，分別是頭、尾兩段
	Project         string         // 目前 session 的 project，同 project 排序小幅加權
	ExcludePersonal bool           // 排除 personal-* project
	Exclude         map[int64]bool // 已注入過的 id
	Limit           int            // default 3
	Now             time.Time      // 計算 summary 衰減的基準時間，零值用 time.Now()（測試注入用）
}

// RecallResult 一筆檢索結果。Score 為 -bm25 加上 2 字 CJK 詞命中加分（越大越相關）；
// Units 為訊息中有幾個「互不相連的片段」出現在這筆記憶裡（英數詞各算一個，
// CJK 段裡被命中窗口覆蓋的連續字元算一個）。
type RecallResult struct {
	Memory
	Score float64
	Units int
}

const (
	recallDefaultLimit = 3
	recallCandidates   = 100
	recallMaxTerms     = 24
	// 門檻用真實 DB 與 vault 樣本校準，寧可漏不可亂給，記憶與筆記內文共用：
	// 分數要過 recallMinScore、至少命中訊息中兩個獨立片段，且不低於第一名的 recallMinRatio。
	recallMinScore = 10.0
	recallMinUnits = 2
	recallMinRatio = 0.6
	// recallBigramWeight 每個命中的 2 字 CJK 詞（不在已命中的 3 字詞內）加的分數。
	recallBigramWeight = 2.0
	// recallProjectBoost 同 project 的排序加權，只影響排序、不影響門檻。
	recallProjectBoost = 1.15
	// summary 依年齡衰減的半衰期與下限，只影響排序、不影響門檻：
	// 舊 summary 描述的狀態多半已過時，同分時應讓較新的 summary 排前面。
	recallSummaryHalfLifeDays = 90.0
	recallSummaryFloor        = 0.25
)

// recallStopBigrams 窗口含其中任一字串就丟掉：高頻虛詞、口語贅字。
var recallStopBigrams = strings.Fields(`
	怎麼 怎么 怎樣 什麼 什么 為什 为什 是不 不是 可以 一下 如何 今天 明天 昨天 這個 这个 那個 那个 我們 我们 你們
	他們 一個 一个 上次 之前 之後 以後 然後 現在 现在 還是 还是 就是 已經 已经 的話 有沒 沒有 没有 要不 能不 幫我
	帮我 請問 一樣 這樣 那樣 這邊 那邊 這裡 那裡 這段 為何 知道 覺得 應該 看看 自己 直接 一直 問題 原因 東西 時候
	有點 順便 檢查 說明 嗎 吗 呢 吧 啊 喔 哦 呀 嘛 了 的 又 請 幫`)

// recallStopWords 英數詞元停用詞。
var recallStopWords = strings.Fields(`the and for with this that what how why can you are was did does not from have
	please about into there then`)

// recallSegment 訊息切出的一段：英數詞（含內部 -_.）或 CJK 連續段。
type recallSegment struct {
	word           string   // 英數詞，CJK 段為空字串
	size           int      // CJK 段的字元數
	pairs, triples []window // CJK 段中不含停用詞的 2 字、3 字窗口
}

// window CJK 段中從第 at 個字元開始的一小段文字。
type window struct {
	at   int
	text string
}

func windows(run []rune, n int) []window {
	var out []window
	for k := 0; k+n <= len(run); k++ {
		w := string(run[k : k+n])
		if !slices.ContainsFunc(recallStopBigrams, func(stop string) bool { return strings.Contains(w, stop) }) {
			out = append(out, window{k, w})
		}
	}
	return out
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r)
}

func isWordRune(r rune) bool {
	return r < 0x2E80 && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

// recallSegments 把訊息切成英數連續段與 CJK 連續段（轉小寫），其他字元當分隔。
func recallSegments(prompt string) []recallSegment {
	var segs []recallSegment
	runes := []rune(strings.ToLower(prompt))
	run := func(i int, in func(rune) bool) []rune {
		j := i
		for j < len(runes) && in(runes[j]) {
			j++
		}
		return runes[i:j]
	}
	for i := 0; i < len(runes); {
		switch r := runes[i]; {
		case isCJK(r):
			cjk := run(i, isCJK)
			segs = append(segs, recallSegment{size: len(cjk), pairs: windows(cjk, 2), triples: windows(cjk, 3)})
			i += len(cjk)
		case isWordRune(r):
			word := run(i, func(r rune) bool { return isWordRune(r) || strings.ContainsRune("-_.", r) })
			w := strings.Trim(string(word), "-_.")
			if utf8.RuneCountInString(w) >= 3 && !slices.Contains(recallStopWords, w) {
				segs = append(segs, recallSegment{word: w})
			}
			i += len(word)
		default:
			i++
		}
	}
	return segs
}

// RecallTerms 回傳拿去 FTS5 trigram MATCH 的查詢詞：英數段 ≥3 字元直接用，
// CJK 段取所有不含停用詞的 3 字窗口。2 字 CJK 詞 trigram 無法 MATCH，不在此列。
func RecallTerms(prompt string) []string {
	return termsOf(prompt, recallMaxTerms)
}

// termsOf 依出現順序切出不重複的查詢詞，最多 limit 個。
func termsOf(prompt string, limit int) []string {
	var terms []string
	for _, s := range recallSegments(prompt) {
		if s.word != "" {
			terms = append(terms, s.word)
		}
		for _, w := range s.triples {
			terms = append(terms, w.text)
		}
	}
	terms = uniq(terms)
	return terms[:min(limit, len(terms))]
}

// recallTermsFor 未截斷時同 RecallTerms；截斷過（parts 為頭、尾兩段）時名額頭尾各半，
// 一邊用不完的名額給另一邊，避免多樣性高的 log 把另一端的提問擠掉。頭段取最前面的詞、
// 尾段取最後面的詞（離訊息兩端最近的地方最可能是提問）。
func recallTermsFor(prompt string, parts []string) []string {
	if len(parts) != 2 {
		return RecallTerms(prompt)
	}
	head := termsOf(parts[0], recallMaxTerms)
	reserved := head[:min(len(head), recallMaxTerms/2)]
	tail := slices.DeleteFunc(termsOf(parts[1], recallMaxTerms*2), func(t string) bool {
		return slices.Contains(reserved, t)
	})
	nt := min(len(tail), recallMaxTerms-len(reserved))
	nh := min(len(head), recallMaxTerms-nt)
	return uniq(slices.Concat(head[:nh], tail[len(tail)-nt:]))
}

// scoreUnits 計算一筆記憶命中了訊息中幾個獨立片段，並回傳 2 字詞加分。
// 2 字詞只在已撈到的候選內做子字串比對，不用來撈候選。
func scoreUnits(segs []recallSegment, hay string) (units int, bonus float64) {
	for _, s := range segs {
		if s.word != "" {
			if strings.Contains(hay, s.word) {
				units++
			}
			continue
		}
		covered := make([]bool, s.size)
		for _, w := range s.triples {
			if strings.Contains(hay, w.text) {
				covered[w.at], covered[w.at+1], covered[w.at+2] = true, true, true
			}
		}
		for _, w := range s.pairs {
			if !(covered[w.at] && covered[w.at+1]) && strings.Contains(hay, w.text) {
				covered[w.at], covered[w.at+1] = true, true
				bonus += recallBigramWeight
			}
		}
		for k, c := range covered {
			if c && (k == 0 || !covered[k-1]) {
				units++
			}
		}
	}
	return units, bonus
}

// lower 同 strings.ToLower，但直接跳過沒有大小寫的中日文（U+3000–U+9FFF），長內文快數倍。
func lower(s string) string {
	b := []byte(s)
	for i := 0; i < len(b); {
		switch c := b[i]; {
		case c < utf8.RuneSelf:
			if 'A' <= c && c <= 'Z' {
				b[i] += 'a' - 'A'
			}
			i++
		case c >= 0xE3 && c <= 0xE9:
			i += 3
		default:
			r, size := utf8.DecodeRune(b[i:])
			if unicode.ToLower(r) != r {
				return strings.ToLower(s)
			}
			i += size
		}
	}
	return string(b)
}

// matcher 對依 bm25 由高到低讀進來的候選算分，記憶與筆記內文共用。
type matcher struct {
	query    string // FTS5 MATCH 字串，沒有查詢詞時為空
	segs     []recallSegment
	maxBonus float64
	top      float64 // 目前最高分
}

func newMatcher(prompt string, parts []string) *matcher {
	m := &matcher{query: ftsPhrases(recallTermsFor(prompt, parts), " OR "), segs: recallSegments(prompt)}
	for _, s := range m.segs {
		m.maxBonus += recallBigramWeight * float64(len(s.pairs))
	}
	return m
}

// score 回傳總分與命中片段數。bm25 加上 2 字詞加分的上限仍過不了門檻時回 errStop：
// 後面的候選 bm25 更低，也都過不了，不必再讀全文。
func (m *matcher) score(rank float64, fields ...string) (float64, int, error) {
	if -rank+m.maxBonus < max(recallMinScore, m.top*recallMinRatio) {
		return 0, 0, errStop
	}
	units, bonus := scoreUnits(m.segs, lower(strings.Join(fields, "\n")))
	score := -rank + bonus
	m.top = max(m.top, score)
	return score, units, nil
}

// passes 是否過門檻。比例門檻以排除已注入項目之前的最高分為基準，避免第一名被去重後次名自己達標。
func (m *matcher) passes(score float64, units int) bool {
	return score >= recallMinScore && units >= recallMinUnits && score >= m.top*recallMinRatio
}

// best 依 rank 分數由高到低取前 limit 筆（0 為預設筆數），同分保留原順序。
func best[T any](hits []T, limit int, rank func(T) float64) []T {
	slices.SortStableFunc(hits, func(a, b T) int {
		if ra, rb := rank(a), rank(b); ra > rb {
			return -1
		} else if ra < rb {
			return 1
		}
		return 0
	})
	if limit <= 0 {
		limit = recallDefaultLimit
	}
	return hits[:min(limit, len(hits))]
}

// Recall 以 FTS5 trigram OR 查詢撈候選、依 bm25（加 2 字詞加分）排序，只回過門檻的
// 前 Limit 筆。不呼叫 embedding 服務；ctx 逾時會中斷查詢。
func (d *DB) Recall(ctx context.Context, opts RecallOptions) ([]RecallResult, error) {
	m := newMatcher(opts.Prompt, opts.Parts)
	cands, err := d.recallScan(ctx, m, opts)
	if err != nil {
		return nil, err
	}
	hits := slices.DeleteFunc(cands, func(c RecallResult) bool {
		return opts.Exclude[c.ID] || !m.passes(c.Score, c.Units)
	})
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	return best(hits, opts.Limit, func(c RecallResult) float64 {
		s := c.Score * recallDecay(c.Memory, now)
		if opts.Project != "" && c.Project == opts.Project {
			s *= recallProjectBoost
		}
		return s
	}), nil
}

// recallDecay 回傳排序用的年齡衰減係數：只有 summary 依 created 衰減
// （0.5^(天數/半衰期)，不低於 recallSummaryFloor），其他 type 一律為 1。
func recallDecay(m Memory, now time.Time) float64 {
	if m.Type != "summary" || m.Created.IsZero() {
		return 1
	}
	days := max(now.Sub(m.Created).Hours()/24, 0)
	return max(recallSummaryFloor, math.Pow(0.5, days/recallSummaryHalfLifeDays))
}

// recallCandidates 回傳未套門檻的候選（已排除 personal，未排除已注入 id），依 bm25 排序。
func (d *DB) recallCandidates(ctx context.Context, opts RecallOptions) ([]RecallResult, error) {
	return d.recallScan(ctx, newMatcher(opts.Prompt, opts.Parts), opts)
}

func (d *DB) recallScan(ctx context.Context, m *matcher, opts RecallOptions) ([]RecallResult, error) {
	if m.query == "" {
		return nil, nil
	}
	var f filter
	f.add("memories_fts MATCH ?", m.query)
	if opts.ExcludePersonal {
		f.add("m.project NOT LIKE ?", personalProjectPrefix+"%")
	}
	out, err := collect(ctx, d, func(rows *sql.Rows, r *RecallResult) error {
		var rank float64
		err := scanMemoryAnd(rows, &r.Memory, &rank)
		if err == nil {
			r.Score, r.Units, err = m.score(rank, r.Content, r.Tags, r.Project)
		}
		return err
	}, `SELECT `+memoryCols+`, f.rank FROM memories_fts f JOIN memories m ON m.id = f.rowid`+
		f.where()+` ORDER BY f.rank LIMIT ?`, append(f.args, recallCandidates+len(opts.Exclude))...)
	if err != nil {
		return nil, fmt.Errorf("recall: %w", err)
	}
	return out, nil
}

// PromptTerms 訊息切出的查詢詞，供比對短字串（例如筆記檔名）用。
type PromptTerms struct {
	strong []string // 英數詞、CJK 3 字窗口
	weak   []string // CJK 2 字窗口
}

// NewPromptTerms 依 recall 的切詞規則切出查詢詞；parts 意義同 RecallOptions.Parts。
func NewPromptTerms(prompt string, parts ...string) PromptTerms {
	pt := PromptTerms{strong: recallTermsFor(prompt, parts)}
	for _, s := range recallSegments(prompt) {
		for _, w := range s.pairs {
			pt.weak = append(pt.weak, w.text)
		}
	}
	pt.weak = uniq(pt.weak)
	return pt
}

// Empty 沒有任何查詢詞。
func (pt PromptTerms) Empty() bool {
	return len(pt.strong) == 0 && len(pt.weak) == 0
}

// Coverage 回傳 target（不分大小寫）被查詢詞覆蓋的字元數：strong 只算 3 字以上的詞，
// all 另含 2 字 CJK 詞；n 為 target 的字元數。
func (pt PromptTerms) Coverage(target string) (strong, all, n int) {
	t := lower(target)
	covered := make([]int8, len(t)) // 以 byte 為位置：0 未覆蓋、1 只被 2 字詞覆蓋、2 被 3 字以上詞覆蓋
	mark := func(terms []string, level int8) {
		for _, term := range terms {
			for from := 0; ; from++ {
				i := strings.Index(t[from:], term)
				if i < 0 {
					break
				}
				from += i
				for k := from; k < from+len(term); k++ {
					covered[k] = max(covered[k], level)
				}
			}
		}
	}
	mark(pt.strong, 2)
	mark(pt.weak, 1)
	for i := range t { // 只看每個字元的第一個 byte
		if covered[i] == 2 {
			strong++
		}
		if covered[i] > 0 {
			all++
		}
		n++
	}
	return strong, all, n
}
