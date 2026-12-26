package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/ggwhite/memory-mcp/internal/db"
	"github.com/ggwhite/memory-mcp/internal/obindex"
	"github.com/ggwhite/memory-mcp/internal/obnote"

	gomcp "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	searchSnippetRunes = 80
	getMaxIDs          = 20
)

// Server MCP server，封裝 DB 操作為 MCP tools。
type Server struct {
	db db.Store
}

// NewServer 建立 MCP server。d 可以是本機 *db.DB 或 httpapi.Client
// 等其他 db.Store 實作（例如 --remote 轉發到中央機器）。
func NewServer(d db.Store) *Server {
	return &Server{db: d}
}

// result 把 store 的回傳值包成 MCP 回覆：錯誤變成 tool error，字串原樣回傳，其餘轉成 JSON。
func result(v any, err error) (*gomcp.CallToolResult, error) {
	if err != nil {
		return gomcp.NewToolResultError(err.Error()), nil
	}
	text, ok := v.(string)
	if !ok {
		data, _ := json.Marshal(v)
		text = string(data)
	}
	return gomcp.NewToolResultText(text), nil
}

func failure(format string, args ...any) (*gomcp.CallToolResult, error) {
	return result(nil, fmt.Errorf(format, args...))
}

// parseSupersedes 嚴格解析 supersedes 參數：接受整數陣列或單一整數（數字須為整數，
// 數字字串也可），其餘（小數、非數字字串、物件、id <= 0）一律回錯誤，避免靜默漏刪舊記憶。
func parseSupersedes(raw any) ([]int64, error) {
	if raw == nil {
		return nil, nil
	}
	// 轉成 JSON 再讀回，讓各種數字型別都變成 json.Number。
	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid supersedes: %w", err)
	}
	var v any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid supersedes: %w", err)
	}
	items, ok := v.([]any)
	if !ok {
		items = []any{v}
	}
	ids := make([]int64, len(items))
	for i, item := range items {
		var num, shown string
		switch n := item.(type) {
		case json.Number:
			num, shown = n.String(), n.String()
		case string:
			num, shown = strings.TrimSpace(n), strconv.Quote(n)
		default:
			return nil, fmt.Errorf("invalid supersedes: expected an array of integer ids, got %T", item)
		}
		if ids[i], err = strconv.ParseInt(num, 10, 64); err != nil {
			return nil, fmt.Errorf("invalid supersedes id %s: must be an integer", shown)
		}
		if ids[i] <= 0 {
			return nil, fmt.Errorf("invalid supersedes id %d: must be positive", ids[i])
		}
	}
	return ids, nil
}

// handleStore 處理 memory_store tool 呼叫。
func (s *Server) handleStore(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	mem := &db.Memory{
		Type:    req.GetString("type", ""),
		Content: req.GetString("content", ""),
		Tags:    req.GetString("tags", ""),
		Project: req.GetString("project", ""),
	}
	var err error
	if mem.Supersedes, err = parseSupersedes(req.GetArguments()["supersedes"]); err != nil {
		return result(nil, err)
	}
	if err := db.CheckProject(mem.Type, mem.Project); err != nil {
		return result(nil, err)
	}
	id, err := s.db.Store(mem)
	if err != nil {
		return result(nil, err)
	}
	out := map[string]any{"id": id}
	if len(mem.Supersedes) > 0 {
		out["deleted"] = mem.Supersedes
	}
	if mem.Redacted > 0 {
		out["redacted"] = mem.Redacted
		out["note"] = fmt.Sprintf("已遮蔽 %d 處敏感內容", mem.Redacted)
	}
	if m, err := s.db.Get(id); err == nil {
		out["created"] = m.Created.Format("2006-01-02T15:04:05")
	}
	return result(out, nil)
}

// handleSearch 處理 memory_search tool 呼叫，compact（預設）只回索引行。
func (s *Server) handleSearch(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	results, err := s.db.Search(db.SearchOptions{
		Query: req.GetString("query", ""),
		Type:  req.GetString("type", ""),
		Limit: req.GetInt("limit", 0),
		Since: req.GetString("since", ""),
		Until: req.GetString("until", ""),
	})
	if err != nil || !req.GetBool("compact", true) {
		return result(results, err)
	}
	if len(results) == 0 {
		return result("No results.", nil)
	}
	lines := make([]string, len(results))
	for i, r := range results {
		lines[i] = db.CompactLine(r.Memory, searchSnippetRunes, true)
	}
	return result(strings.Join(lines, "\n"), nil)
}

// handleGet 依 ID 取回全文，找不到的標示 not found。
func (s *Server) handleGet(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	ids, err := db.ParseIDs(req.GetString("ids", ""))
	if err != nil {
		return result(nil, err)
	}
	if len(ids) == 0 {
		return failure("ids is required")
	}
	if len(ids) > getMaxIDs {
		return failure("too many ids: %d (max %d)", len(ids), getMaxIDs)
	}
	found, err := s.db.GetMany(ids)
	if err != nil {
		return result(nil, err)
	}
	byID := make(map[int64]string, len(found))
	for _, m := range found {
		byID[m.ID] = db.FormatFull(m)
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		if parts[i] = byID[id]; parts[i] == "" {
			parts[i] = fmt.Sprintf("#%d not found", id)
		}
	}
	return result(strings.Join(parts, "\n\n"), nil)
}

// handleTimeline 回傳同 project 前後記憶的索引，中心那筆以「→」標示。
func (s *Server) handleTimeline(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	id := int64(req.GetFloat("id", 0))
	if id <= 0 {
		return failure("id is required")
	}
	memories, err := s.db.Timeline(id, req.GetInt("before", 3), req.GetInt("after", 3))
	return result(strings.Join(db.TimelineLines(memories, id, searchSnippetRunes), "\n"), err)
}

// handleList 處理 memory_list tool 呼叫。
func (s *Server) handleList(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	limit := req.GetInt("limit", 10)
	if limit <= 0 {
		limit = 10
	}
	return result(s.db.List(db.ListOptions{
		Type: req.GetString("type", ""), Limit: limit, Since: req.GetString("since", ""),
	}))
}

// handleDelete 處理 memory_delete tool 呼叫。
func (s *Server) handleDelete(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	id := int64(req.GetFloat("id", 0))
	if id <= 0 {
		return failure("id is required")
	}
	return result(map[string]any{"deleted": true}, s.db.Delete(id))
}

// handleContext 產生 bounded 記憶摘要。
func (s *Server) handleContext(_ context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	return result(s.db.Context(db.ContextOptions{
		Type:    req.GetString("type", ""),
		Project: req.GetString("project", ""),
		Limit:   req.GetInt("limit", 0),
		Full:    req.GetBool("full", false),
	}))
}

// obSearcher 只有本機 DB 支援的筆記內文搜尋（--remote 轉發時不支援）。
type obSearcher interface {
	ObSearch(ctx context.Context, query string, limit int, excludePrefixes []string) ([]db.ObHit, error)
}

// handleObSearch 搜尋 Obsidian 筆記內文，回傳路徑與命中處片段。
func (s *Server) handleObSearch(ctx context.Context, req gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
	query := strings.TrimSpace(req.GetString("query", ""))
	if query == "" {
		return failure("query is required")
	}
	searcher, ok := s.db.(obSearcher)
	if !ok {
		return failure("ob_search requires a local database")
	}
	_, display, ok := obnote.Root()
	if !ok {
		return failure("obsidian vault not found (set MEMORY_MCP_OB)")
	}
	hits, err := searcher.ObSearch(ctx, query, req.GetInt("limit", 0), obindex.ExcludeFromEnv())
	if err == nil && len(hits) == 0 {
		return result("No results.", nil)
	}
	for i := range hits {
		hits[i].Path = display + "/" + hits[i].Path
	}
	return result(strings.TrimSuffix(db.FormatObHits(hits), "\n"), err)
}

// MCPServer 建立並回傳已註冊 tools 的 MCP server 實例。
func (s *Server) MCPServer() *mcpserver.MCPServer {
	srv := mcpserver.NewMCPServer(
		"memory-mcp", "1.0.0",
		mcpserver.WithToolCapabilities(true),
	)

	srv.AddTool(gomcp.NewTool("memory_store",
		gomcp.WithDescription("Persist a piece of knowledge across sessions. Use PROACTIVELY when: you fix a tricky bug (type=til), the user corrects your approach or states a preference (type=feedback), you finish a work session (type=summary), or you discover cross-project architectural knowledge (type=knowledge). Don't wait to be asked — store immediately when something is worth remembering. When this memory replaces older ones (a corrected rule, a newer decision), pass their ids in supersedes so they are deleted."),
		gomcp.WithString("type", gomcp.Required(), gomcp.Description("feedback=user preferences/corrections, til=technical solutions, summary=session/work summaries, knowledge=cross-project insights")),
		gomcp.WithString("content", gomcp.Required(), gomcp.Description("Memory content — be specific and self-contained so it's useful without context")),
		gomcp.WithString("tags", gomcp.Description("Comma-separated tags for categorization")),
		gomcp.WithString("project", gomcp.Description("Project name for scoping")),
		gomcp.WithArray("supersedes", gomcp.WithIntegerItems(), gomcp.Description("Ids of older memories this one replaces (a corrected rule, a newer decision); they are deleted. If any id doesn't exist, nothing is stored")),
	), s.handleStore)

	srv.AddTool(gomcp.NewTool("memory_search",
		gomcp.WithDescription("Search past memories (FTS5 + semantic). Returns one index line per hit by default (id, type, project, date, 80-char snippet); call memory_get with the ids you need for full content. Use when: starting a new task, hitting a familiar-looking problem, needing to recall user preferences, or working on a project you've touched before."),
		gomcp.WithString("query", gomcp.Required(), gomcp.Description("Search keywords — supports CJK, minimum 3 characters")),
		gomcp.WithString("type", gomcp.Description("Filter by type: feedback, til, summary, knowledge")),
		gomcp.WithNumber("limit", gomcp.Description("Max results (default 5)")),
		gomcp.WithString("since", gomcp.Description("Only memories created at or after this time: relative Nh/Nd/Nw (e.g. 24h, 7d, 2w) or absolute YYYY-MM-DD")),
		gomcp.WithString("until", gomcp.Description("Only memories created at or before this time: relative Nh/Nd/Nw or absolute YYYY-MM-DD (inclusive of that whole day)")),
		gomcp.WithBoolean("compact", gomcp.Description("true (default) = index lines only; false = full JSON results")),
	), s.handleSearch)

	srv.AddTool(gomcp.NewTool("memory_get",
		gomcp.WithDescription("Fetch full content of memories by id, after memory_search / memory_context gave you the ids."),
		gomcp.WithString("ids", gomcp.Required(), gomcp.Description("Comma-separated ids, e.g. \"1030,1027\" (max 20)")),
	), s.handleGet)

	srv.AddTool(gomcp.NewTool("memory_timeline",
		gomcp.WithDescription("Show memories stored before and after a given memory in the same project, as index lines. Use to follow a chain of session summaries."),
		gomcp.WithNumber("id", gomcp.Required(), gomcp.Description("Center memory id")),
		gomcp.WithNumber("before", gomcp.Description("How many earlier memories (default 3, max 10)")),
		gomcp.WithNumber("after", gomcp.Description("How many later memories (default 3, max 10)")),
	), s.handleTimeline)

	srv.AddTool(gomcp.NewTool("memory_list",
		gomcp.WithDescription("List recent memories chronologically. Use to review what was stored recently or browse by type."),
		gomcp.WithString("type", gomcp.Description("Filter by type: feedback, til, summary, knowledge")),
		gomcp.WithNumber("limit", gomcp.Description("Max results (default 10)")),
		gomcp.WithString("since", gomcp.Description("Time range in Nd format, e.g. 7d for last 7 days")),
	), s.handleList)

	srv.AddTool(gomcp.NewTool("memory_delete",
		gomcp.WithDescription("Delete a memory by ID. Use to remove outdated or incorrect memories."),
		gomcp.WithNumber("id", gomcp.Required(), gomcp.Description("Memory ID to delete")),
	), s.handleDelete)

	srv.AddTool(gomcp.NewTool("memory_context",
		gomcp.WithDescription("Get an index of recent memories (one line each, 120-char snippet). With project and no type: global feedback (project=global) + that project's feedback + latest summaries + til/knowledge. Use at the START of a session or when switching projects; then call memory_get for full content."),
		gomcp.WithString("type", gomcp.Description("Filter by type: feedback, til, summary, knowledge")),
		gomcp.WithString("project", gomcp.Description("Project name (lowercase basename of the working directory)")),
		gomcp.WithNumber("limit", gomcp.Description("Max memories when not in project mode (default 20)")),
		gomcp.WithBoolean("full", gomcp.Description("true = full content grouped by type (legacy format)")),
	), s.handleContext)

	srv.AddTool(gomcp.NewTool("ob_search",
		gomcp.WithDescription("Search the bodies of the user's Obsidian vault notes (indexed by `memory-mcp ob-index`, refreshed at SessionStart). Returns one note path per hit plus an ~80-char snippet around the first match; Read the file for full content. Use when the user refers to something they wrote down in their notes."),
		gomcp.WithString("query", gomcp.Required(), gomcp.Description("Space-separated words; all must appear (case-insensitive). Supports CJK")),
		gomcp.WithNumber("limit", gomcp.Description("Max results (default 5)")),
	), s.handleObSearch)

	return srv
}
