package cli

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/ggwhite/memory-mcp/internal/compact"
	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/llm"

	"github.com/spf13/cobra"
)

// compactLLM 建立月度彙整用的 LLM client，測試時替換成假實作。
var compactLLM = resolveLLM

// batchTimeout 會多次呼叫 LLM 的維護指令（compact、consolidate、mental build）的整體時間上限。
const batchTimeout = 30 * time.Minute

func init() {
	compactCmd.Flags().String("older-than", "60d", "only compact summaries created before this age (Nd format)")
	compactCmd.Flags().String("project", "", "limit to one project")
	compactCmd.Flags().Bool("apply", false, "actually merge and delete (default is a dry run)")
	rootCmd.AddCommand(compactCmd)
}

var compactCmd = command("compact", "Roll up old summaries into one summary per project and month (dry run unless --apply)", nil, doCompact)

func doCompact(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("compact"); err != nil {
		return err
	}
	return withDB(func(d *db.DB) error {
		groups, err := compact.Plan(d, str(cmd, "older-than"), str(cmd, "project"))
		if err != nil {
			return err
		}
		printCompactPlan(groups)
		if !on(cmd, "apply") {
			fmt.Println("Dry run: nothing changed, re-run with --apply to merge")
			return nil
		}
		if len(groups) == 0 {
			return nil
		}
		client, err := compactLLM(d)
		if err != nil {
			return err
		}
		if client == nil {
			return fmt.Errorf("compact: LLM not configured (%s)", llm.DisabledReason(os.Getenv))
		}
		// 任何變更之前先備份所有即將被刪除的記憶。
		backup, err := compact.WriteBackup(backupDir(), groups, time.Now())
		if err != nil {
			return err
		}
		fmt.Printf("Backup: %s\n", backup)

		ctx, cancel := context.WithTimeout(context.Background(), batchTimeout)
		defer cancel()
		outcomes := compact.Apply(ctx, d, groups, compact.Deps{
			LLM:  client,
			Logf: func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) },
		})
		var merged, deleted int
		for _, o := range outcomes {
			if o.Err == nil {
				merged++
				deleted += len(o.Group.Memories)
				fmt.Printf("%s %s: %s -> #%d\n", o.Group.Project, o.Group.Month, db.IDRefs(o.Group.IDs()), o.NewID)
			}
		}
		skipped := len(outcomes) - merged
		fmt.Printf("Merged %d groups (%d memories deleted), %d skipped\n", merged, deleted, skipped)
		if merged == 0 {
			cmd.SilenceUsage = true
			return fmt.Errorf("compact: all %d groups skipped", skipped)
		}
		return nil
	})
}

// printCompactPlan 列出每個要合併的群組與合計，dry run 與 --apply 都會先印。
func printCompactPlan(groups []compact.Group) {
	var rows, chars int
	for _, g := range groups {
		rows += len(g.Memories)
		chars += g.Chars()
		fmt.Printf("%s %s: %d memories, %d chars, %s\n", g.Project, g.Month, len(g.Memories), g.Chars(), db.IDRefs(g.IDs()))
	}
	fmt.Printf("Total: %d groups, %d memories, %d chars\n", len(groups), rows, chars)
}
