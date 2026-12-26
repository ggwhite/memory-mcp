package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/hook"
	"github.com/ggwhite/memory-mcp/internal/obindex"
	"github.com/ggwhite/memory-mcp/internal/obnote"

	"github.com/spf13/cobra"
)

const (
	recallTimeout     = 300 * time.Millisecond
	recallMinRunes    = 4
	recallSnippetRune = 60
	recallNoteLimit   = 3
	// recallBodyMarker 加在內文命中的筆記路徑後面，跟檔名命中區分。
	recallBodyMarker = "（內文）"
	// recallMaxPromptRunes 訊息超過這麼多字時只取頭尾各一半切詞：貼長 log 時中段只會拖慢
	// 逐筆比對，而提問可能在 log 前或後，頭尾都要留。
	recallMaxPromptRunes = 500
	// recallNoteMargin 走訪 vault 要比整體期限早這麼久放棄，好讓記憶結果仍能輸出。
	recallNoteMargin = 50 * time.Millisecond
	recallHeader     = "## 相關記憶（依本則訊息自動檢索，需要全文用 memory_get）\n"
)

func init() {
	recallCmd.Flags().Bool("hook", false, "Claude Code UserPromptSubmit hook mode: read hook JSON from stdin, print relevant memories, never fail")
	rootCmd.AddCommand(recallCmd)
}

var recallCmd = command("recall", "Inject memories relevant to the current prompt (UserPromptSubmit hook)", nil, func(cmd *cobra.Command, args []string) error {
	if !on(cmd, "hook") {
		return fmt.Errorf("use --hook")
	}
	debug.SetGCPercent(-1) // 只活幾十毫秒、最多讀 150 份內文，回收記憶體只會拖慢使用者的訊息
	runRecallHook(os.Stdin, os.Stdout, os.Stderr, recallTimeout, openLocalDB)
	return nil
})

type openFunc = func() (*db.DB, error)

// openLocalDB recall 只查本機 DB，設定了 --remote 時回錯誤；不設 embedder，不呼叫 embedding 服務。
func openLocalDB() (*db.DB, error) {
	if remoteURL() != "" {
		return nil, errors.New("recall does not support --remote")
	}
	return db.Open(resolveDBPath())
}

// outcome 背景工作的結果；panic 會轉成 err。
type outcome[T any] struct {
	v   T
	err error
}

// spawn 在 goroutine 執行 fn，panic 時 recover 成錯誤，避免 hook 以 exit 2 擋住使用者訊息。
func spawn[T any](fn func() (T, error)) <-chan outcome[T] {
	ch := make(chan outcome[T], 1)
	go func() {
		var o outcome[T]
		defer func() {
			if r := recover(); r != nil {
				o.err = fmt.Errorf("panic: %v", r)
			}
			ch <- o
		}()
		o.v, o.err = fn()
	}()
	return ch
}

// recallQuery 一次 recall 的訊息與 session 資訊。
type recallQuery struct {
	prompt     string
	parts      []string // prompt 截斷過時的頭、尾兩段
	sessionID  string
	project    string
	registered bool // 登記過的工作專案
}

// runRecallHook 在 timeout 內完成檢索；任何錯誤、panic 或逾時只往 stderr 寫一行，stdout 保持空白。
// 記憶（DB）與筆記（vault）平行查，DB 逾時時仍輸出期限內完成的筆記。
func runRecallHook(stdin io.Reader, stdout, stderr io.Writer, timeout time.Duration, open openFunc) {
	logf := func(format string, args ...any) { fmt.Fprintf(stderr, "memory-mcp recall: "+format+"\n", args...) }
	defer func() {
		if r := recover(); r != nil {
			logf("panic: %v", r)
		}
	}()
	if hook.Summarizing() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	var in hook.Input
	select {
	case o := <-spawn(func() (in hook.Input, err error) {
		err = json.NewDecoder(stdin).Decode(&in)
		return in, err
	}):
		if o.err != nil {
			logf("parse hook input: %v", o.err)
			return
		}
		in = o.v
	case <-ctx.Done():
		logf("timeout after %s", timeout)
		return
	}
	q := recallQuery{sessionID: in.SessionID}
	if q.prompt, q.parts = recallPrompt(in.Prompt); q.prompt == "" {
		return
	}
	q.project, q.registered = hook.Resolve(in.Cwd)

	memCh := spawn(func() ([]db.RecallResult, error) { return recallMemories(ctx, open, q) })
	// 登記過的工作專案不比對 Obsidian 筆記。
	var noteCh <-chan outcome[[]noteHit]
	if !q.registered {
		noteCh = spawn(func() ([]noteHit, error) { return recallNotes(ctx, open, q.prompt, q.parts, q.sessionID) })
	}
	var memories []db.RecallResult
	var notes []noteHit
	for memCh != nil || noteCh != nil {
		select {
		case o := <-memCh:
			memCh, memories = nil, o.v
			if o.err != nil {
				logf("%v", o.err)
			}
		case o := <-noteCh:
			noteCh, notes = nil, o.v
			if o.err != nil {
				logf("skip ob notes: %v", o.err)
			}
		case <-ctx.Done():
			memCh, noteCh = nil, nil
			logf("timeout after %s", timeout)
		}
	}
	if len(memories) == 0 && len(notes) == 0 {
		return
	}

	out := recallHeader
	var ids []int64
	var paths []string
	for _, r := range memories {
		ids = append(ids, r.ID)
		out += db.CompactLine(r.Memory, recallSnippetRune, true) + "\n"
	}
	for _, n := range notes {
		paths = append(paths, n.path)
		out += "- 筆記 " + n.path
		if n.body {
			out += recallBodyMarker
		}
		out += "\n"
	}
	if err := errors.Join(hook.AddInjected(q.sessionID, ids), hook.AddInjectedNotes(q.sessionID, paths)); err != nil {
		logf("save state: %v", err)
	}
	fmt.Fprint(stdout, out)
}

// systemMarkers Claude Code 以 UserPromptSubmit 送進來的系統訊息（背景任務通知、system reminder、
// 本機指令輸出）開頭標記，內容與使用者提問無關。
var systemMarkers = []string{"<task-notification", "<system-reminder", "[SYSTEM NOTIFICATION", "<local-command-", "<command-name>"}

// recallPrompt 只留第一個系統訊息標記之前的使用者文字並去頭尾空白；太短或 / 開頭回空字串；超過
// recallMaxPromptRunes 時取頭尾各半，中間以空白分隔，避免頭尾黏成假的 3 字窗口，並回傳頭、尾兩段供查詢詞分配名額。
func recallPrompt(raw string) (string, []string) {
	for _, m := range systemMarkers {
		raw, _, _ = strings.Cut(raw, m)
	}
	prompt := strings.TrimSpace(raw)
	if utf8.RuneCountInString(prompt) < recallMinRunes || strings.HasPrefix(prompt, "/") {
		return "", nil
	}
	r := []rune(prompt)
	if len(r) <= recallMaxPromptRunes {
		return prompt, nil
	}
	half := recallMaxPromptRunes / 2
	parts := []string{string(r[:half]), string(r[len(r)-half:])}
	return strings.Join(parts, " "), parts
}

func recallMemories(ctx context.Context, open openFunc, q recallQuery) ([]db.RecallResult, error) {
	d, err := open()
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return d.Recall(ctx, db.RecallOptions{
		Prompt:          q.prompt,
		Parts:           q.parts,
		Project:         q.project,
		ExcludePersonal: q.registered,
		Exclude:         hook.LoadInjected(q.sessionID),
	})
}

// noteHit 一筆筆記結果：顯示路徑（同時是去重 key）與是否為內文命中。
type noteHit struct {
	path string
	body bool
}

// recallNotes 先比對 vault 筆記檔名，名額有剩再查 DB 的筆記內文索引；vault 不存在回空。
// 走訪與內文查詢都比整體期限早 recallNoteMargin 放棄：走訪逾時回錯誤，內文查詢逾時或出錯只略過內文。
func recallNotes(ctx context.Context, open openFunc, prompt string, parts []string, sessionID string) ([]noteHit, error) {
	root, display, ok := obnote.Root()
	if !ok {
		return nil, nil
	}
	if dl, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, dl.Add(-recallNoteMargin))
		defer cancel()
	}
	entries, err := obnote.Load(ctx, root)
	if err != nil {
		return nil, err
	}
	exclude := make(map[string]bool)
	for p := range hook.LoadInjectedNotes(sessionID) {
		if rel, ok := strings.CutPrefix(p, display+"/"); ok {
			exclude[rel] = true
		}
	}
	var out []noteHit
	for _, e := range obnote.Match(db.NewPromptTerms(prompt, parts...), entries, exclude, recallNoteLimit) {
		out = append(out, noteHit{path: display + "/" + e.Rel})
		exclude[e.Rel] = true
	}
	if len(out) >= recallNoteLimit {
		return out, nil
	}
	select {
	case o := <-spawn(func() ([]db.ObHit, error) {
		d, err := open()
		if err != nil {
			return nil, err
		}
		defer d.Close()
		return d.ObRecall(ctx, db.ObRecallOptions{
			Prompt: prompt, Parts: parts, Exclude: exclude, Limit: recallNoteLimit - len(out),
			ExcludePrefixes: obindex.ExcludeFromEnv(),
			SkipPath:        obnote.GenericNote,
		})
	}):
		for _, h := range o.v {
			out = append(out, noteHit{path: display + "/" + h.Path, body: true})
		}
	case <-ctx.Done():
	}
	return out, nil
}

var contextLineID = regexp.MustCompile(`(?m)^- #(\d+) `)

// contextIDs 從 context 輸出的索引行取出記憶 id。
func contextIDs(out string) []int64 {
	var ids []int64
	for _, m := range contextLineID.FindAllStringSubmatch(out, -1) {
		if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}
