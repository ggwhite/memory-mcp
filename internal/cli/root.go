// Package cli 定義 memory-mcp 的所有子指令。
package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/embed"
	"github.com/ggwhite/memory-mcp/internal/httpapi"

	"github.com/spf13/cobra"
)

var (
	dbPath     string
	jsonFlag   bool
	remoteFlag string
)

// version 由 build 時的 -ldflags "-X github.com/ggwhite/memory-mcp/internal/cli.version=..." 注入。
var version = "dev"

var rootCmd = &cobra.Command{
	Use:   "memory-mcp",
	Short: "Cross-session persistent memory for AI coding agents",
}

// Execute 執行 CLI root command。
func Execute() error {
	rootCmd.Version = version
	return rootCmd.Execute()
}

func init() {
	// 錯誤由 main 統一印一次，避免 cobra 再印一份 "Error: ..."。
	rootCmd.SilenceErrors = true
	rootCmd.PersistentFlags().StringVar(&dbPath, "db", "", "database path (default ~/.local/share/memory-mcp/memory.db)")
	rootCmd.PersistentFlags().BoolVar(&jsonFlag, "json", false, "output JSON format")
	rootCmd.PersistentFlags().StringVar(&remoteFlag, "remote", "", "remote memory-mcp REST API URL (e.g. http://127.0.0.1:8766); overrides --db. Also settable via MEMORY_MCP_REMOTE env var")
}

type runFunc = func(cmd *cobra.Command, args []string) error

// command 建立一個子指令；args 為 nil 時不限制參數。
func command(use, short string, args cobra.PositionalArgs, run runFunc) *cobra.Command {
	return &cobra.Command{Use: use, Short: short, Args: args, RunE: run}
}

// 以下讀取已註冊的 flag；名稱都是常數，不會讀不到。
func str(cmd *cobra.Command, name string) string  { v, _ := cmd.Flags().GetString(name); return v }
func num(cmd *cobra.Command, name string) int     { v, _ := cmd.Flags().GetInt(name); return v }
func on(cmd *cobra.Command, name string) bool     { v, _ := cmd.Flags().GetBool(name); return v }
func dec(cmd *cobra.Command, name string) float64 { v, _ := cmd.Flags().GetFloat64(name); return v }

func defaultDBPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "memory-mcp", "memory.db")
}

// resolveDBPath 依 --db、MEMORY_MCP_DB、預設路徑的順序決定本機 DB 路徑。
func resolveDBPath() string {
	if dbPath != "" {
		return dbPath
	}
	if p := os.Getenv("MEMORY_MCP_DB"); p != "" {
		return p
	}
	return defaultDBPath()
}

// backupDir compact 與 consolidate 變更前的備份目錄。
func backupDir() string {
	return filepath.Join(filepath.Dir(resolveDBPath()), "backups")
}

// remoteURL 依 --remote、MEMORY_MCP_REMOTE 決定遠端位址，空字串表示用本機 DB。
func remoteURL() string {
	if remoteFlag != "" {
		return remoteFlag
	}
	return os.Getenv("MEMORY_MCP_REMOTE")
}

func openDB() (*db.DB, error) {
	d, err := db.Open(resolveDBPath())
	if err != nil {
		return nil, err
	}
	d.SetEmbedder(embed.NewOllamaEmbedderFromEnv())
	return d, nil
}

// openStore 依 --remote / MEMORY_MCP_REMOTE 決定要操作本機 SQLite
// 還是透過 HTTP 轉發到遠端 memory-mcp（例如 SSH tunnel 過去的另一台機器）。
func openStore() (db.Store, error) {
	if remote := remoteURL(); remote != "" {
		return httpapi.NewClient(remote), nil
	}
	return openDB()
}

// withStore 開啟本機或遠端 store 執行 fn，結束後關閉。
func withStore(fn func(d db.Store) error) error {
	d, err := openStore()
	if err != nil {
		return err
	}
	defer d.Close()
	return fn(d)
}

// withDB 同 withStore，但只用本機 DB；呼叫前先以 refuseRemote 擋掉 --remote。
func withDB(fn func(d *db.DB) error) error {
	d, err := openDB()
	if err != nil {
		return err
	}
	defer d.Close()
	return fn(d)
}

// refuseRemote 需要本機 DB 的指令在 --remote / MEMORY_MCP_REMOTE 下一律拒絕。
func refuseRemote(name string) error {
	if remoteURL() != "" {
		return fmt.Errorf("%s only supports local DB, not --remote", name)
	}
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// output 有 --json 時印 v，否則呼叫 text 印文字。
func output(v any, text func()) error {
	if jsonFlag {
		return printJSON(v)
	}
	text()
	return nil
}

// parseID 解析記憶 id。
func parseID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid id: %w", err)
	}
	return id, nil
}

// parsePrefixedID 解析可帶前綴的 id（例如 3 或 o3），kind 用在錯誤訊息。
func parsePrefixedID(s, prefix, kind string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimPrefix(s, prefix), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid %s id %q", kind, s)
	}
	return id, nil
}
