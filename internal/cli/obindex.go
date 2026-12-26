package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/obindex"
	"github.com/ggwhite/memory-mcp/internal/obnote"

	"github.com/spf13/cobra"
)

// obSyncHookBudget context --hook 同步筆記內文索引的時間上限，逾時只略過，下次 session 再補。
const obSyncHookBudget = 1500 * time.Millisecond

func init() {
	obIndexCmd.Flags().Bool("full", false, "re-read every note and rebuild the full-text index")
	obSearchCmd.Flags().IntP("limit", "n", 5, "max results")
	rootCmd.AddCommand(obIndexCmd, obSearchCmd)
}

// withVault 確認 vault 存在後開啟本機 DB 執行 fn。
func withVault(fn func(d *db.DB, root, display string) error) error {
	root, display, ok := obnote.Root()
	if !ok {
		return errors.New("obsidian vault not found (set MEMORY_MCP_OB)")
	}
	d, err := openLocalDB()
	if err != nil {
		return err
	}
	defer d.Close()
	return fn(d, root, display)
}

func syncObIndex(ctx context.Context, full bool) (st obindex.Stats, err error) {
	err = withVault(func(d *db.DB, root, _ string) (err error) {
		st, err = obindex.Sync(ctx, d, root, obindex.Options{Full: full, Exclude: obindex.ExcludeFromEnv()})
		return err
	})
	return st, err
}

var obIndexCmd = command("ob-index", "Sync Obsidian note bodies into the local search index (incremental)", cobra.NoArgs, doObIndex)

func doObIndex(cmd *cobra.Command, args []string) error {
	st, err := syncObIndex(context.Background(), on(cmd, "full"))
	if err != nil {
		return err
	}
	ms := st.Elapsed.Milliseconds()
	return output(map[string]any{"scanned": st.Scanned, "updated": st.Updated, "deleted": st.Deleted, "ms": ms}, func() {
		fmt.Printf("scanned=%d updated=%d deleted=%d ms=%d\n", st.Scanned, st.Updated, st.Deleted, ms)
	})
}

var obSearchCmd = command("ob-search <query>", "Search Obsidian note bodies (run ob-index first)", cobra.MinimumNArgs(1), doObSearch)

func doObSearch(cmd *cobra.Command, args []string) error {
	return withVault(func(d *db.DB, _, display string) error {
		hits, err := d.ObSearch(context.Background(), strings.Join(args, " "), num(cmd, "limit"), obindex.ExcludeFromEnv())
		if err != nil {
			return err
		}
		for i := range hits {
			hits[i].Path = display + "/" + hits[i].Path
		}
		return output(hits, func() {
			if len(hits) == 0 {
				fmt.Println("No results.")
			}
			fmt.Print(db.FormatObHits(hits))
		})
	})
}

// syncObIndexHook SessionStart 時在 budget 內增量同步筆記內文索引；設定 --remote、vault 不存在或任何錯誤都靜默略過。
// 逾時時已提交的批次保留，下次再補。
func syncObIndexHook(budget time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	select {
	case <-spawn(func() (obindex.Stats, error) { return syncObIndex(ctx, false) }):
	case <-ctx.Done():
	}
}
