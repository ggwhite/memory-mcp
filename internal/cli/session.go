package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/hook"
	"github.com/ggwhite/memory-mcp/internal/summarize"

	"github.com/spf13/cobra"
)

// runContextHook SessionStart hook：任何錯誤都靜默，不輸出也不回傳錯誤。
func runContextHook() {
	if hook.Summarizing() {
		return
	}
	// 筆記內文索引與 context 平行，輸出後最多再等到 obSyncHookBudget。
	synced := make(chan struct{})
	go func() {
		defer close(synced)
		syncObIndexHook(obSyncHookBudget)
	}()
	defer func() { <-synced }()
	in := hook.ReadStdin()
	withStore(func(d db.Store) error {
		out, err := d.Context(db.ContextOptions{Project: hook.Project(in.Cwd)})
		if err != nil {
			return err
		}
		// 記下已注入的 id，讓 recall --hook 同一 session 不重複注入。
		hook.AddInjected(in.SessionID, contextIDs(out))
		fmt.Print(out)
		return nil
	})
}

func init() {
	summarizeCmd.Flags().Bool("hook", false, "Claude Code SessionEnd hook mode: spawn a background worker and return immediately")
	summarizeCmd.Flags().String("worker", "", "internal: run summary from saved hook input file")
	summarizeCmd.Flags().MarkHidden("worker")
	rootCmd.AddCommand(summarizeCmd)
}

var summarizeCmd = command("summarize", "Auto-summarize a Claude Code session into a summary memory (SessionEnd hook)", nil, doSummarize)

func doSummarize(cmd *cobra.Command, args []string) error {
	if file := str(cmd, "worker"); file != "" {
		runSummarizeWorker(file)
		return nil
	}
	if !on(cmd, "hook") {
		return fmt.Errorf("use --hook")
	}
	if !hook.Summarizing() {
		if err := startSummarizeWorker(); err != nil {
			summarizeLogf("- - hook: %v", err)
		}
	}
	return nil
}

// summarizeLLM 建立 SessionEnd worker 用的 LLM client，測試時替換成假實作。
var summarizeLLM = resolveLLM

// summarizeLogf 追加一行到 DB 同目錄的 summarize.log。
func summarizeLogf(format string, args ...any) {
	dir := filepath.Dir(defaultDBPath())
	if dbPath != "" {
		dir = filepath.Dir(dbPath)
	}
	f, err := os.OpenFile(filepath.Join(dir, "summarize.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, args...))
}

// startSummarizeWorker 前景：把 hook JSON 存成暫存檔，fork 背景 worker 後立即返回。
func startSummarizeWorker() (err error) {
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return fmt.Errorf("stdin is a terminal")
	}
	data, err := io.ReadAll(os.Stdin)
	if err != nil || len(data) == 0 {
		return fmt.Errorf("empty stdin")
	}
	tmp, err := os.CreateTemp("", "memory-mcp-summarize-*.json")
	if err != nil {
		return fmt.Errorf("temp file: %w", err)
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	tmp.Write(data)
	tmp.Close()
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("executable: %w", err)
	}
	args := []string{"summarize", "--worker", tmp.Name()}
	if dbPath != "" {
		args = append(args, "--db", dbPath)
	}
	if remoteFlag != "" {
		args = append(args, "--remote", remoteFlag)
	}
	c := exec.Command(exe, args...)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	return c.Process.Release()
}

// runSummarizeWorker 背景：讀暫存檔後刪除，執行摘要並寫 log。
func runSummarizeWorker(file string) {
	f, err := os.Open(file)
	os.Remove(file)
	if err != nil {
		summarizeLogf("- - worker: read input: %v", err)
		return
	}
	in := hook.Read(f)
	f.Close()

	d, err := openStore()
	if err != nil {
		summarizeLogf("%s - worker: open store: %v", in.SessionID, err)
		return
	}
	defer d.Close()
	// 每日次數上限記在本機 DB；--remote 時沒有本機 DB，不計次數。
	local, _ := d.(*db.DB)
	client, err := summarizeLLM(local)
	if err != nil {
		summarizeLogf("%s - worker: llm config: %v", in.SessionID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	summarize.Run(ctx, in, summarize.Deps{
		Store: d,
		LLM:   client,
		Logf:  summarizeLogf,
		// summary 寫入後在同一個背景 worker 內做增量 mental build，hook 前景路徑不受影響。
		OnStored: func(project string, _ int64) { buildMentalAfterSummary(local, client, project, in.SessionID) },
	})
}
