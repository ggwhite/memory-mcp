// Package httpapi 提供 memory-mcp 的 REST JSON API：Server 把 db.Store
// 包成 HTTP handler（給中央機器常駐），Client 則是反向實作 db.Store，
// 把每個操作轉發成 HTTP 呼叫（給遠端機器用 --remote 連過去）。
// 設計給 SSH tunnel／VPN 這種已授權的私有連線用，不做額外認證。
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/ggwhite/memory-mcp/internal/db"
)

// Server 把 db.Store 包成 HTTP handler。
type Server struct {
	store db.Store
}

// NewServer 建立 REST API server。
func NewServer(s db.Store) *Server {
	return &Server{store: s}
}

// statusError 帶有 HTTP 狀態碼的錯誤；其他錯誤一律回 500。
type statusError struct {
	status int
	error
}

func withStatus(status int, err error) error {
	if err == nil {
		return nil
	}
	return statusError{status, err}
}

// plainText 不轉 JSON、直接以純文字回傳的內容。
type plainText string

// handle 把回傳值寫成 JSON（plainText 則為純文字），錯誤寫成 {"error": "..."}。
func handle(fn func(r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if text, ok := v.(plainText); ok && err == nil {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Write([]byte(text))
			return
		}
		status := http.StatusOK
		if err != nil {
			status = http.StatusInternalServerError
			var se statusError
			if errors.As(err, &se) {
				status = se.status
			}
			v = map[string]string{"error": err.Error()}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
}

func decode(r *http.Request, v any) error {
	return withStatus(http.StatusBadRequest, json.NewDecoder(r.Body).Decode(v))
}

func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, withStatus(http.StatusBadRequest, err)
}

// queryInt 讀整數參數，沒有或格式不對時為 0。
func queryInt(r *http.Request, key string) int {
	n, _ := strconv.Atoi(r.URL.Query().Get(key))
	return n
}

// Handler 建立掛好所有路由的 http.Handler。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for pattern, fn := range map[string]func(r *http.Request) (any, error){
		"POST /v1/store":                 s.storeMemory,
		"GET /v1/memories":               s.getMany,
		"GET /v1/memories/{id}/timeline": s.timeline,
		"GET /v1/memories/{id}":          s.get,
		"PUT /v1/memories/{id}":          s.update,
		"DELETE /v1/memories/{id}":       s.delete,
		"GET /v1/search":                 s.search,
		"GET /v1/list":                   s.list,
		"GET /v1/stats":                  func(*http.Request) (any, error) { return s.store.Stats() },
		"GET /v1/context":                s.context,
		"GET /v1/export":                 func(*http.Request) (any, error) { return s.store.ExportAll() },
		"POST /v1/import":                s.importBatch,
	} {
		mux.HandleFunc(pattern, handle(fn))
	}
	return mux
}

func (s *Server) storeMemory(r *http.Request) (any, error) {
	var mem db.Memory
	if err := decode(r, &mem); err != nil {
		return nil, err
	}
	if err := db.CheckProject(mem.Type, mem.Project); err != nil {
		return nil, withStatus(http.StatusBadRequest, err)
	}
	id, err := s.store.Store(&mem)
	if errors.Is(err, db.ErrSupersededNotFound) {
		return nil, withStatus(http.StatusNotFound, err)
	}
	out := map[string]any{"id": id, "redacted": mem.Redacted}
	if len(mem.Supersedes) > 0 {
		out["deleted"] = mem.Supersedes
	}
	return out, err
}

func (s *Server) getMany(r *http.Request) (any, error) {
	ids, err := db.ParseIDs(r.URL.Query().Get("ids"))
	if err != nil {
		return nil, withStatus(http.StatusBadRequest, err)
	}
	return s.store.GetMany(ids)
}

func (s *Server) timeline(r *http.Request) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	memories, err := s.store.Timeline(id, queryInt(r, "before"), queryInt(r, "after"))
	return memories, withStatus(http.StatusNotFound, err)
}

func (s *Server) get(r *http.Request) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	m, err := s.store.Get(id)
	return m, withStatus(http.StatusNotFound, err)
}

func (s *Server) update(r *http.Request) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	var body struct {
		Content string `json:"content"`
	}
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	return map[string]bool{"updated": true}, s.store.Update(id, body.Content)
}

func (s *Server) delete(r *http.Request) (any, error) {
	id, err := pathID(r)
	if err != nil {
		return nil, err
	}
	return map[string]bool{"deleted": true}, s.store.Delete(id)
}

func (s *Server) search(r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.store.Search(db.SearchOptions{
		Query: q.Get("q"), Type: q.Get("type"), Limit: queryInt(r, "limit"), Since: q.Get("since"), Until: q.Get("until"),
	})
}

func (s *Server) list(r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.store.List(db.ListOptions{Type: q.Get("type"), Limit: queryInt(r, "limit"), Since: q.Get("since")})
}

func (s *Server) context(r *http.Request) (any, error) {
	q := r.URL.Query()
	summary, err := s.store.Context(db.ContextOptions{
		Type: q.Get("type"), Project: q.Get("project"), Limit: queryInt(r, "limit"), Full: q.Get("full") == "1",
	})
	return plainText(summary), err
}

func (s *Server) importBatch(r *http.Request) (any, error) {
	var memories []db.Memory
	if err := decode(r, &memories); err != nil {
		return nil, err
	}
	if err := db.CheckImport(memories); err != nil {
		return nil, withStatus(http.StatusBadRequest, err)
	}
	n, err := s.store.ImportBatch(memories)
	return map[string]int{"imported": n}, err
}
