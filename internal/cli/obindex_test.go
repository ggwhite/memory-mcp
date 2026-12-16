package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/obindex"
	"github.com/ggwhite/memory-mcp/internal/obnote"
)

func TestSyncObIndexHook(t *testing.T) {
	dir := t.TempDir()
	vault := filepath.Join(dir, "vault")
	os.MkdirAll(filepath.Join(vault, "研究"), 0o755)
	os.MkdirAll(filepath.Join(vault, "私人"), 0o755)
	os.WriteFile(filepath.Join(vault, "研究/a.md"), []byte("露營車改車"), 0o644)
	os.WriteFile(filepath.Join(vault, "私人/b.md"), []byte("排除"), 0o644)
	dbFile := filepath.Join(dir, "m.db")
	t.Setenv(obnote.RootEnv, vault)
	t.Setenv("MEMORY_MCP_DB", dbFile)
	t.Setenv("MEMORY_MCP_REMOTE", "")
	t.Setenv(obindex.ExcludeEnv, "私人")

	syncObIndexHook(5 * time.Second)

	d, err := db.Open(dbFile)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	st, err := d.ObNoteStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := st["研究/a.md"]; !ok || len(st) != 1 {
		t.Errorf("indexed %v, want only 研究/a.md", st)
	}
}

func TestSyncObIndexHookSkipsRemote(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.md"), []byte("x"), 0o644)
	t.Setenv(obnote.RootEnv, dir)
	dbFile := filepath.Join(t.TempDir(), "m.db")
	t.Setenv("MEMORY_MCP_DB", dbFile)
	t.Setenv("MEMORY_MCP_REMOTE", "http://127.0.0.1:1")
	syncObIndexHook(time.Second)
	if _, err := os.Stat(dbFile); err == nil {
		t.Error("remote mode must not create or sync a local DB")
	}
}
