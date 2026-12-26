package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/compact"
	"github.com/ggwhite/memory-mcp/internal/consolidate"
	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/llm"

	"github.com/spf13/cobra"
)

// consolidateLLM 建立整併用的 LLM client，測試時替換成假實作；回傳 nil 表示走啟發式。
var consolidateLLM = resolveLLM

func init() {
	f := consolidateCmd.Flags()
	f.String("project", "", "consolidate one project")
	f.Bool("all", false, "consolidate every project")
	f.String("type", consolidate.DefaultType, "memory type to consolidate")
	f.Float64("threshold", consolidate.DefaultTrigramThreshold, "character-trigram Jaccard similarity threshold (used when a pair lacks comparable embeddings)")
	f.Float64("cosine-threshold", consolidate.DefaultCosineThreshold, "embedding cosine similarity threshold (used when both memories have a vector from the same model)")
	f.Int("max-cluster", consolidate.DefaultMaxCluster, "max members per cluster (larger similarity chains are split around seeds)")
	f.Bool("apply", false, "write observations (default only prints the plan)")

	observationCmd := &cobra.Command{Use: "observation", Short: "List or delete observations produced by consolidate"}
	observationListCmd.Flags().String("project", "", "limit to one project")
	observationCmd.AddCommand(observationListCmd, observationDeleteCmd)
	rootCmd.AddCommand(consolidateCmd, observationCmd)
}

// oneScope 檢查 --project 與 --all 剛好指定一個。
func oneScope(cmd *cobra.Command, name string) error {
	if on(cmd, "all") == (str(cmd, "project") != "") {
		return fmt.Errorf("%s: specify exactly one of --project or --all", name)
	}
	return nil
}

var consolidateCmd = command("consolidate", "Merge near-duplicate memories into observations (plan only unless --apply)", nil, doConsolidate)

func doConsolidate(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("consolidate"); err != nil {
		return err
	}
	if err := oneScope(cmd, "consolidate"); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	return withDB(func(d *db.DB) error {
		client, err := consolidateLLM(d)
		if err != nil {
			return err
		}
		if client == nil {
			fmt.Fprintf(out, "LLM: not configured (%s), using heuristic\n", llm.DisabledReason(os.Getenv))
		} else {
			fmt.Fprintf(out, "LLM: %s\n", client.Name())
		}
		ctx, cancel := context.WithTimeout(context.Background(), batchTimeout)
		defer cancel()
		res, err := consolidate.Propose(ctx, d, consolidate.Options{
			Project: str(cmd, "project"), All: on(cmd, "all"), Type: str(cmd, "type"), LLM: client,
			Thresholds: consolidate.Thresholds{Trigram: dec(cmd, "threshold"), Cosine: dec(cmd, "cosine-threshold")},
			MaxCluster: num(cmd, "max-cluster"),
		})
		if err != nil {
			return err
		}
		printConsolidatePlan(out, res)
		if len(res.Proposals) == 0 && len(res.Failures) > 0 {
			cmd.SilenceUsage = true
			return fmt.Errorf("consolidate: all %d clusters failed", len(res.Failures))
		}
		if !on(cmd, "apply") {
			fmt.Fprintln(out, "Plan only: nothing changed, re-run with --apply to write")
			return nil
		}
		if len(res.Proposals) == 0 {
			return nil
		}
		// 任何變更之前先備份既有 observations（含已停用）與本次提案，與 compact 同目錄、同命名規則。
		before, err := d.ListObservations(db.ObservationFilter{AllProjects: true, IncludeInactive: true})
		if err != nil {
			return err
		}
		backup, err := compact.WriteJSONBackup(backupDir(), "consolidate-"+time.Now().Format("20060102-150405"),
			consolidateBackupPayload(before, res.Proposals))
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Backup: %s\n", backup)
		ids, err := d.SaveObservations(res.Proposals)
		if err != nil {
			return err
		}
		for i, p := range res.Proposals {
			p.ID = ids[i]
			fmt.Fprintf(out, "%s %s: %s\n", p.Project, p.Type, strings.TrimPrefix(db.ObservationLine(p, 120), "- "))
		}
		fmt.Fprintf(out, "Wrote %d observations\n", len(ids))
		return nil
	})
}

// consolidateBackupPayload 組備份內容；沒有既有 observation 時寫 [] 而不是 null。
func consolidateBackupPayload(before, proposals []db.Observation) map[string]any {
	return map[string]any{"observations": append([]db.Observation{}, before...), "proposals": proposals}
}

// printConsolidatePlan 列出提案（新增或更新既有 o<id>）、LLM 失敗而跳過的群組與合計；plan 與 --apply 都會先印。
func printConsolidatePlan(out io.Writer, res consolidate.Result) {
	var refined int
	for _, p := range res.Proposals {
		label := "new"
		if p.ID != 0 {
			label = fmt.Sprintf("o%d refine", p.ID)
			refined++
		}
		fmt.Fprintf(out, "%s %s: %s ×%d %s %s (ev: %s)\n", p.Project, p.Type, label, p.ProofCount, p.Source,
			db.Snippet(p.Content, 120), db.IDRefs(p.Evidence))
	}
	for _, f := range res.Failures {
		fmt.Fprintf(out, "%s %s: skipped %s: %v\n", f.Cluster.Project, f.Cluster.Type,
			db.IDRefs(f.Cluster.IDs()), f.Err)
	}
	fmt.Fprintf(out, "Total: %d proposed (%d new, %d refine), %d unchanged, %d rejected, %d failed\n",
		len(res.Proposals), len(res.Proposals)-refined, refined, res.Unchanged, res.Rejected, len(res.Failures))
}

var observationListCmd = command("list", "List active observations", nil, doObservationList)

func doObservationList(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("observation list"); err != nil {
		return err
	}
	return withDB(func(d *db.DB) error {
		project := str(cmd, "project")
		obs, err := d.ListObservations(db.ObservationFilter{Project: project, AllProjects: project == ""})
		if err != nil {
			return err
		}
		return output(obs, func() {
			for _, o := range obs {
				fmt.Fprintf(cmd.OutOrStdout(), "o%d %s %s ×%d %s %s %s (ev: %s)\n", o.ID, o.Project, o.Type, o.ProofCount, o.Source,
					o.Updated.Format(time.DateOnly), db.Snippet(o.Content, 120), db.IDRefs(o.Evidence))
			}
		})
	})
}

var observationDeleteCmd = command("delete <id>", "Deactivate an observation (accepts 3 or o3); its evidence memories show in context again", cobra.ExactArgs(1), doObservationDelete)

func doObservationDelete(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("observation delete"); err != nil {
		return err
	}
	id, err := parsePrefixedID(args[0], "o", "observation")
	if err != nil {
		return err
	}
	return withDB(func(d *db.DB) error {
		if err := d.DeactivateObservation(id); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Deactivated o%d (evidence memories show in context again)\n", id)
		return nil
	})
}
