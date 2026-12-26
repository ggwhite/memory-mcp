package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/httpapi"
	memcp "github.com/ggwhite/memory-mcp/internal/mcp"

	mcpserver "github.com/mark3labs/mcp-go/server"
	"github.com/spf13/cobra"
)

func init() {
	f := storeCmd.Flags()
	f.StringP("type", "t", "", "memory type (feedback|til|summary|knowledge)")
	storeCmd.MarkFlagRequired("type")
	f.String("tags", "", "comma-separated tags")
	f.String("project", "", "project name")
	f.String("supersedes", "", "comma-separated ids of older memories this one replaces; they are deleted (fails without storing if any id is missing)")

	f = searchCmd.Flags()
	f.String("type", "", "filter by memory type")
	f.IntP("limit", "n", 5, "max results")
	f.String("since", "", "only memories created at/after: Nh, Nd, Nw or YYYY-MM-DD")
	f.String("until", "", "only memories created at/before: Nh, Nd, Nw or YYYY-MM-DD (inclusive of that day)")
	f.Bool("compact", false, "print one index line per result")

	f = listCmd.Flags()
	f.String("type", "", "filter by memory type")
	f.IntP("limit", "n", 10, "max results")
	f.String("since", "", "show memories since (Nd format, e.g. 7d)")

	exportCmd.Flags().String("format", "json", "export format")

	f = contextCmd.Flags()
	f.String("type", "", "filter by memory type")
	f.String("project", "", "filter to a specific project")
	f.IntP("limit", "n", 20, "max memories to include")
	f.Bool("full", false, "print full content instead of index lines")
	f.Bool("hook", false, "Claude Code SessionStart hook mode: read hook JSON from stdin, use cwd basename as project, never fail")

	timelineCmd.Flags().Int("before", 3, "earlier memories to show (max 10)")
	timelineCmd.Flags().Int("after", 3, "later memories to show (max 10)")

	serveCmd.Flags().String("http", "", "listen on this addr as an HTTP MCP server (e.g. 127.0.0.1:8766); empty = stdio")
	serveCmd.Flags().String("http-api", "", "listen on this addr as a REST JSON API server (always local DB, for --remote clients to connect to)")

	rootCmd.AddCommand(storeCmd, searchCmd, listCmd, deleteCmd, updateCmd, statsCmd, exportCmd, importCmd,
		serveCmd, contextCmd, reindexCmd, getCmd, timelineCmd)
}

var storeCmd = command("store <content>", "Store a new memory", cobra.ExactArgs(1), doStore)

func doStore(cmd *cobra.Command, args []string) error {
	mem := &db.Memory{Type: str(cmd, "type"), Content: args[0], Tags: str(cmd, "tags"), Project: str(cmd, "project")}
	if err := db.CheckProject(mem.Type, mem.Project); err != nil {
		return err
	}
	var err error
	if mem.Supersedes, err = db.ParseIDs(str(cmd, "supersedes")); err != nil {
		return err
	}
	return withStore(func(d db.Store) error {
		id, err := d.Store(mem)
		if err != nil {
			return err
		}
		if mem.Redacted > 0 {
			fmt.Fprintf(os.Stderr, "已遮蔽 %d 處敏感內容\n", mem.Redacted)
		}
		out := map[string]any{"id": id, "redacted": mem.Redacted}
		if len(mem.Supersedes) > 0 {
			out["deleted"] = mem.Supersedes
		}
		return output(out, func() {
			fmt.Printf("Stored memory #%d\n", id)
			for _, old := range mem.Supersedes {
				fmt.Printf("Deleted superseded memory #%d\n", old)
			}
		})
	})
}

// printFull 逐筆印全文，中間空一行。
func printFull(memories []db.Memory) {
	for i, m := range memories {
		if i > 0 {
			fmt.Println()
		}
		fmt.Println(db.FormatFull(m))
	}
}

var searchCmd = command("search <query>", "Search memories with FTS5", cobra.ExactArgs(1), doSearch)

func doSearch(cmd *cobra.Command, args []string) error {
	return withStore(func(d db.Store) error {
		results, err := d.Search(db.SearchOptions{
			Query: args[0], Type: str(cmd, "type"), Limit: num(cmd, "limit"), Since: str(cmd, "since"), Until: str(cmd, "until"),
		})
		if err != nil {
			return err
		}
		return output(results, func() {
			memories := make([]db.Memory, len(results))
			for i, r := range results {
				memories[i] = r.Memory
				if on(cmd, "compact") {
					fmt.Println(db.CompactLine(r.Memory, 80, true))
				}
			}
			if !on(cmd, "compact") {
				printFull(memories)
			}
		})
	})
}

var listCmd = command("list", "List memories", nil, doList)

func doList(cmd *cobra.Command, args []string) error {
	return withStore(func(d db.Store) error {
		memories, err := d.List(db.ListOptions{Type: str(cmd, "type"), Limit: num(cmd, "limit"), Since: str(cmd, "since")})
		if err != nil {
			return err
		}
		return output(memories, func() { printFull(memories) })
	})
}

var getCmd = command("get <id>...", "Show full content of memories by id", cobra.MinimumNArgs(1), doGet)

func doGet(cmd *cobra.Command, args []string) error {
	ids, err := db.ParseIDs(strings.Join(args, " "))
	if err != nil {
		return err
	}
	return withStore(func(d db.Store) error {
		memories, err := d.GetMany(ids)
		if err != nil {
			return err
		}
		return output(memories, func() {
			printFull(memories)
			found := make(map[int64]bool, len(memories))
			for _, m := range memories {
				found[m.ID] = true
			}
			for _, id := range ids {
				if !found[id] {
					fmt.Fprintf(os.Stderr, "#%d not found\n", id)
				}
			}
		})
	})
}

var timelineCmd = command("timeline <id>", "Show memories before and after a memory in the same project", cobra.ExactArgs(1), doTimeline)

func doTimeline(cmd *cobra.Command, args []string) error {
	id, err := parseID(args[0])
	if err != nil {
		return err
	}
	return withStore(func(d db.Store) error {
		memories, err := d.Timeline(id, num(cmd, "before"), num(cmd, "after"))
		if err != nil {
			return err
		}
		return output(memories, func() { fmt.Println(strings.Join(db.TimelineLines(memories, id, 80), "\n")) })
	})
}

var deleteCmd = command("delete <id>", "Delete a memory by ID", cobra.ExactArgs(1), doDelete)

func doDelete(cmd *cobra.Command, args []string) error {
	return change(args[0], "deleted", "Deleted", func(d db.Store, id int64) error { return d.Delete(id) })
}

var updateCmd = command("update <id> <content>", "Update a memory's content", cobra.ExactArgs(2), doUpdate)

func doUpdate(cmd *cobra.Command, args []string) error {
	return change(args[0], "updated", "Updated", func(d db.Store, id int64) error { return d.Update(id, args[1]) })
}

// change 對單一記憶執行 fn 並印出結果。
func change(arg, key, verb string, fn func(d db.Store, id int64) error) error {
	id, err := parseID(arg)
	if err != nil {
		return err
	}
	return withStore(func(d db.Store) error {
		if err := fn(d, id); err != nil {
			return err
		}
		return output(map[string]bool{key: true}, func() { fmt.Printf("%s memory #%d\n", verb, id) })
	})
}

var statsCmd = command("stats", "Show memory statistics", nil, doStats)

func doStats(cmd *cobra.Command, args []string) error {
	return withStore(func(d db.Store) error {
		s, err := d.Stats()
		if err != nil {
			return err
		}
		return output(s, func() {
			fmt.Printf("Total: %d\n", s.Total)
			for typ, n := range s.ByType {
				fmt.Printf("  %s: %d\n", typ, n)
			}
			if s.Earliest != "" {
				fmt.Printf("Earliest: %s\n", strings.Split(s.Earliest, "T")[0])
				fmt.Printf("Latest: %s\n", strings.Split(s.Latest, "T")[0])
			}
		})
	})
}

var exportCmd = command("export", "Export all memories as JSON", nil, doExport)

func doExport(cmd *cobra.Command, args []string) error {
	return withStore(func(d db.Store) error {
		memories, err := d.ExportAll()
		if err != nil {
			return err
		}
		return printJSON(memories)
	})
}

var importCmd = command("import <file>", "Import memories from JSON file", cobra.ExactArgs(1), doImport)

func doImport(cmd *cobra.Command, args []string) error {
	data, err := os.ReadFile(args[0])
	if err != nil {
		return fmt.Errorf("read file: %w", err)
	}
	var memories []db.Memory
	if err := json.Unmarshal(data, &memories); err != nil {
		return fmt.Errorf("parse JSON: %w", err)
	}
	if err := db.CheckImport(memories); err != nil {
		return err
	}
	return withStore(func(d db.Store) error {
		n, err := d.ImportBatch(memories)
		if err != nil {
			return err
		}
		return output(map[string]int{"imported": n}, func() { fmt.Printf("Imported %d memories\n", n) })
	})
}

var serveCmd = command("serve", "Start MCP server (stdio by default, or HTTP with --http)", nil, doServe)

func doServe(cmd *cobra.Command, args []string) error {
	// --http-api 是給其他機器用 --remote 連過來的中央伺服器模式，
	// 一定操作本機 DB，不會再往外轉發。
	if addr := str(cmd, "http-api"); addr != "" {
		return withDB(func(d *db.DB) error { return http.ListenAndServe(addr, httpapi.NewServer(d).Handler()) })
	}
	return withStore(func(d db.Store) error {
		srv := memcp.NewServer(d).MCPServer()
		// --http 啟 StreamableHTTP 單一 server，各 session 連同一個 URL
		// （對齊 docs-rag），避免每個 session fork 一支 stdio server。
		if addr := str(cmd, "http"); addr != "" {
			return mcpserver.NewStreamableHTTPServer(srv).Start(addr)
		}
		return mcpserver.ServeStdio(srv)
	})
}

var contextCmd = command("context", "Show a bounded memory digest for context injection", nil, doContext)

func doContext(cmd *cobra.Command, args []string) error {
	if on(cmd, "hook") {
		runContextHook()
		return nil
	}
	return withStore(func(d db.Store) error {
		summary, err := d.Context(db.ContextOptions{
			Type: str(cmd, "type"), Project: str(cmd, "project"), Limit: num(cmd, "limit"), Full: on(cmd, "full"),
		})
		if err != nil {
			return err
		}
		fmt.Print(summary)
		return nil
	})
}

var reindexCmd = command("reindex", "Backfill or refresh semantic search embeddings for stored memories", nil, doReindex)

func doReindex(cmd *cobra.Command, args []string) error {
	if remoteURL() != "" {
		return fmt.Errorf("reindex only operates on the local database, not --remote")
	}
	return withDB(func(d *db.DB) error {
		stats, err := d.Reindex(context.Background())
		if err != nil {
			return err
		}
		err = output(stats, func() {
			fmt.Printf("Reindexed %d/%d memories (%d failed)\n", stats.Processed, stats.Total, stats.Failed)
		})
		if err != nil || stats.Failed == 0 {
			return err
		}
		if stats.Processed == 0 {
			cmd.SilenceUsage = true
			return fmt.Errorf("reindex failed for all %d memories, first error: %w", stats.Failed, stats.FirstErr)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "reindex: %d failed, first error: %v\n", stats.Failed, stats.FirstErr)
		return nil
	})
}
