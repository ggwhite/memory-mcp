package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// schema 已完整時，Open 不可等待其他連線持有的寫鎖（hook 只有 300 ms）。
func TestOpenDoesNotWaitForWriterWhenSchemaIsCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	conn, err := d.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	opened := make(chan error, 1)
	go func() {
		d2, err := Open(path)
		if err == nil {
			d2.Close()
		}
		opened <- err
	}()
	select {
	case err := <-opened:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Error("Open waited for the write lock")
	}
	conn.ExecContext(context.Background(), "ROLLBACK")
}

// 少了任何一個物件或 source 欄位，都要重新跑 migrate。
func TestOpenRestoresMissingObjects(t *testing.T) {
	for _, drop := range []string{
		`DROP INDEX memories_created`, `DROP TRIGGER ob_notes_au`, `DROP TABLE llm_usage`, `ALTER TABLE memories DROP COLUMN source`,
	} {
		path := filepath.Join(t.TempDir(), "m.db")
		d, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.db.Exec(drop); err != nil {
			t.Fatalf("%s: %v", drop, err)
		}
		if current(context.Background(), d.db) {
			t.Errorf("%s: schema still reported as current", drop)
		}
		d.Close()
		if d, err = Open(path); err != nil {
			t.Fatal(err)
		}
		if !current(context.Background(), d.db) {
			t.Errorf("%s: not restored by Open", drop)
		}
		d.Close()
	}
}
