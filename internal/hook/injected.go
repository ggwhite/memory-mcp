package hook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const maxSessionIDLen = 128

// InjectedPath 同一 session 已注入記憶 id 的狀態檔路徑；session_id 為空回空字串。
// session_id 只保留英數、-、_，其餘換成 _，避免路徑穿越。
func InjectedPath(sessionID string) string {
	safe := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return r
		}
		return '_'
	}, sessionID)
	if safe == "" {
		return ""
	}
	if len(safe) > maxSessionIDLen {
		safe = safe[:maxSessionIDLen]
	}
	return filepath.Join(os.TempDir(), "memory-mcp", "recall-"+safe+".json")
}

type injectedState struct {
	IDs   []int64  `json:"ids"`
	Notes []string `json:"notes,omitempty"`
}

// loadState 讀取狀態檔；檔案不存在或壞掉回零值。
func loadState(sessionID string) injectedState {
	var st injectedState
	path := InjectedPath(sessionID)
	if path == "" {
		return st
	}
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &st) != nil {
		return injectedState{}
	}
	return st
}

func setOf[T comparable](items []T) map[T]bool {
	out := make(map[T]bool, len(items))
	for _, v := range items {
		out[v] = true
	}
	return out
}

// LoadInjected 讀取 session 已注入的記憶 id。
func LoadInjected(sessionID string) map[int64]bool {
	return setOf(loadState(sessionID).IDs)
}

// LoadInjectedNotes 讀取 session 已注入的筆記路徑。
func LoadInjectedNotes(sessionID string) map[string]bool {
	return setOf(loadState(sessionID).Notes)
}

// AddInjected 把記憶 id 與筆記路徑併入 session 狀態檔；session_id 為空或沒有新項目時不做事。
func AddInjected(sessionID string, ids []int64, notes ...string) error {
	path := InjectedPath(sessionID)
	if path == "" || len(ids)+len(notes) == 0 {
		return nil
	}
	st := loadState(sessionID)
	st.IDs, st.Notes = merge(st.IDs, ids), merge(st.Notes, notes)
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return WriteFile(path, data)
}

// merge 把 add 中還沒有的項目接在 have 後面。
func merge[T comparable](have, add []T) []T {
	for _, v := range add {
		if !slices.Contains(have, v) {
			have = append(have, v)
		}
	}
	return have
}
