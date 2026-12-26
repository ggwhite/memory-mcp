package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/llm"
	"github.com/ggwhite/memory-mcp/internal/mental"

	"github.com/spf13/cobra"
)

// mentalLLM 建立 mental build 用的 LLM client，測試時替換成假實作；回傳 nil 表示沒有設定 LLM。
var mentalLLM = resolveLLM

func init() {
	mentalAddCmd.Flags().String("project", "", "project the question belongs to (required)")
	mentalListCmd.Flags().String("project", "", "limit to one project")
	mentalBuildCmd.Flags().String("project", "", "build one project's mental models")
	mentalBuildCmd.Flags().Bool("all", false, "build every project's mental models")
	mentalBuildCmd.Flags().Bool("force", false, "rebuild even when the project has no new memories")
	mentalCmd := &cobra.Command{Use: "mental", Short: "Standing per-project questions whose LLM-built answers are shown in context"}
	mentalCmd.AddCommand(mentalAddCmd, mentalListCmd, mentalRmCmd, mentalBuildCmd)
	rootCmd.AddCommand(mentalCmd)
}

var mentalAddCmd = command("add --project p <question>", "Add a standing question for a project (answer is filled by mental build)", cobra.ExactArgs(1), doMentalAdd)

func doMentalAdd(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("mental add"); err != nil {
		return err
	}
	project := str(cmd, "project")
	if project == "" {
		return fmt.Errorf("mental add: --project is required")
	}
	return withDB(func(d *db.DB) error {
		id, err := d.AddMentalModel(project, args[0])
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Added m%d (run `memory-mcp mental build --project %s` to answer it)\n", id, project)
		return nil
	})
}

var mentalListCmd = command("list", "List mental models and their current answers", nil, doMentalList)

func doMentalList(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("mental list"); err != nil {
		return err
	}
	return withDB(func(d *db.DB) error {
		project := str(cmd, "project")
		ms, err := d.ListMentalModels(db.MentalModelFilter{Project: project, AllProjects: project == ""})
		if err != nil {
			return err
		}
		return output(ms, func() {
			out := cmd.OutOrStdout()
			for _, m := range ms {
				if m.Answer == "" {
					fmt.Fprintf(out, "m%d %s (not built) Q: %s\n", m.ID, m.Project, m.Question)
					continue
				}
				fmt.Fprintf(out, "m%d %s %s %s Q: %s\n  %s\n", m.ID, m.Project, m.Updated.Format(time.DateOnly), m.Source, m.Question,
					strings.ReplaceAll(m.Answer, "\n", "\n  "))
			}
		})
	})
}

var mentalRmCmd = command("rm <id>", "Delete a mental model (accepts 3 or m3)", cobra.ExactArgs(1), doMentalRm)

func doMentalRm(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("mental rm"); err != nil {
		return err
	}
	id, err := parsePrefixedID(args[0], "m", "mental model")
	if err != nil {
		return err
	}
	return withDB(func(d *db.DB) error {
		if err := d.DeleteMentalModel(id); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Removed m%d\n", id)
		return nil
	})
}

var mentalBuildCmd = command("build (--project p | --all)", "Answer mental models with the LLM (skips projects without new memories unless --force)", nil, doMentalBuild)

func doMentalBuild(cmd *cobra.Command, args []string) error {
	if err := refuseRemote("mental build"); err != nil {
		return err
	}
	if err := oneScope(cmd, "mental build"); err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	return withDB(func(d *db.DB) error {
		client, err := mentalLLM(d)
		if err != nil {
			return err
		}
		if client == nil {
			fmt.Fprintf(out, "LLM not configured (%s), nothing built\n", llm.DisabledReason(os.Getenv))
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), batchTimeout)
		defer cancel()
		res, err := mental.Build(ctx, d, client, mental.Options{
			Project: str(cmd, "project"), All: on(cmd, "all"), Force: on(cmd, "force"),
		})
		if err != nil {
			return err
		}
		for _, m := range res.Built {
			fmt.Fprintf(out, "built m%d %s: %s (%d sources)\n", m.ID, m.Project, db.Snippet(m.Question, 80), len(m.SourceIDs))
		}
		for _, m := range res.Unchanged {
			fmt.Fprintf(out, "unchanged m%d %s: no new memories since last build\n", m.ID, m.Project)
		}
		for _, m := range res.Empty {
			fmt.Fprintf(out, "empty m%d %s: no memories to build from\n", m.ID, m.Project)
		}
		for _, f := range res.Failures {
			fmt.Fprintf(out, "skipped m%d: %v\n", f.Model.ID, f.Err)
		}
		fmt.Fprintf(out, "Total: %d built, %d unchanged, %d empty, %d failed\n",
			len(res.Built), len(res.Unchanged), len(res.Empty), len(res.Failures))
		if len(res.Built) == 0 && len(res.Failures) > 0 {
			cmd.SilenceUsage = true
			return fmt.Errorf("mental build: all %d attempted builds failed", len(res.Failures))
		}
		return nil
	})
}

// buildMentalAfterSummary SessionEnd worker 存好 summary 後，對該 project 做增量 mental build；
// 只在背景 worker 內呼叫，沒有本機 DB（--remote）、沒有 LLM 或 project 沒有 mental model 時不做事，
// 結果與失敗只寫進 summarize log。
func buildMentalAfterSummary(d *db.DB, client llm.Client, project, sessionID string) {
	if d == nil || client == nil {
		return
	}
	logf := func(format string, args ...any) {
		summarizeLogf(sessionID+" "+project+" "+format, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := mental.Build(ctx, d, client, mental.Options{Project: project})
	if err != nil {
		logf("mental: %v", err)
	}
	for _, m := range res.Built {
		logf("mental built m%d", m.ID)
	}
	for _, f := range res.Failures {
		logf("mental skipped m%d: %v", f.Model.ID, f.Err)
	}
}
