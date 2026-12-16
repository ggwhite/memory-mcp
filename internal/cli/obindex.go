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

var errNoVault = errors.New("obsidian vault not found (set MEMORY_MCP_OB)")

var obIndexCmd = &cobra.Command{
	Use:   "ob-index",
	Short: "Sync Obsidian note bodies into the local search index (incremental)",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		full, _ := cmd.Flags().GetBool("full")
		root, _, ok := obnote.Root()
		if !ok {
			return errNoVault
		}
		d, err := openLocalDB()
		if err != nil {
			return err
		}
		defer d.Close()
		st, err := obindex.Sync(context.Background(), d, root, obindex.Options{Full: full, Exclude: obindex.ExcludeFromEnv()})
		if err != nil {
			return err
		}
		ms := st.Elapsed.Milliseconds()
		if jsonFlag {
			return printJSON(map[string]any{"scanned": st.Scanned, "updated": st.Updated, "deleted": st.Deleted, "ms": ms})
		}
		fmt.Printf("scanned=%d updated=%d deleted=%d ms=%d\n", st.Scanned, st.Updated, st.Deleted, ms)
		return nil
	},
}

var obSearchCmd = &cobra.Command{
	Use:   "ob-search <query>",
	Short: "Search Obsidian note bodies (run ob-index first)",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		limit, _ := cmd.Flags().GetInt("limit")
		_, display, ok := obnote.Root()
		if !ok {
			return errNoVault
		}
		d, err := openLocalDB()
		if err != nil {
			return err
		}
		defer d.Close()
		hits, err := d.ObSearch(context.Background(), strings.Join(args, " "), limit, obindex.ExcludeFromEnv())
		if err != nil {
			return err
		}
		for i := range hits {
			hits[i].Path = display + "/" + hits[i].Path
		}
		if jsonFlag {
			return printJSON(hits)
		}
		if len(hits) == 0 {
			fmt.Println("No results.")
			return nil
		}
		fmt.Print(db.FormatObHits(hits))
		return nil
	},
}

func init() {
	obIndexCmd.Flags().Bool("full", false, "re-read every note and rebuild the full-text index")
	obSearchCmd.Flags().IntP("limit", "n", 5, "max results")
	rootCmd.AddCommand(obIndexCmd, obSearchCmd)
}

// syncObIndexHook SessionStart 時在 budget 內增量同步筆記內文索引；設定 --remote、vault 不存在或任何錯誤都靜默略過。
// 逾時時已提交的批次保留，下次再補。
func syncObIndexHook(budget time.Duration) {
	root, _, ok := obnote.Root()
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	done := spawn(func() (obindex.Stats, error) {
		d, err := openLocalDB()
		if err != nil {
			return obindex.Stats{}, err
		}
		defer d.Close()
		return obindex.Sync(ctx, d, root, obindex.Options{Exclude: obindex.ExcludeFromEnv()})
	})
	select {
	case <-done:
	case <-ctx.Done():
	}
}
