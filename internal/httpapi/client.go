package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ggwhite/memory-mcp/internal/db"
)

// Client 實作 db.Store，把每個操作轉發到遠端 memory-mcp REST API。
// 給 --remote 用，透過 SSH tunnel 之類的私有連線存取中央機器的資料庫。
type Client struct {
	baseURL string
	hc      *http.Client
}

// NewClient 建立指向 baseURL（例如 http://127.0.0.1:8766）的遠端 Store。
func NewClient(baseURL string) *Client {
	return &Client{baseURL: baseURL, hc: &http.Client{Timeout: 10 * time.Second}}
}

// send 送出請求（body 非 nil 時轉成 JSON），回傳狀態碼與回應內容。
func (c *Client) send(method, path string, query url.Values, body any) (int, []byte, error) {
	u := c.baseURL + path
	if query != nil {
		u += "?" + query.Encode()
	}
	var reqBody io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("marshal request: %w", err)
		}
		reqBody = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, u, reqBody)
	if err != nil {
		return 0, nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("remote request to %s: %w", u, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, data, nil
}

// call 送出請求並把 JSON 回應解成 T；失敗時回 T 的零值。
func call[T any](c *Client, method, path string, query url.Values, body any) (T, error) {
	var out, zero T
	status, data, err := c.send(method, path, query, body)
	if err != nil {
		return zero, err
	}
	if status >= 300 {
		var errBody struct {
			Error string `json:"error"`
		}
		json.Unmarshal(data, &errBody)
		if errBody.Error != "" {
			return zero, fmt.Errorf("remote: %s", errBody.Error)
		}
		return zero, fmt.Errorf("remote: unexpected status %d", status)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return zero, err
	}
	return out, nil
}

// params 由 key、value 交錯的清單組出查詢參數，略過空值。
func params(kv ...string) url.Values {
	q := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
	return q
}

// limitParam 正數才送出，其餘交給 server 用預設值。
func limitParam(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func memoryPath(id int64) string {
	return "/v1/memories/" + strconv.FormatInt(id, 10)
}

// Store 見 db.Store。
func (c *Client) Store(mem *db.Memory) (int64, error) {
	out, err := call[struct {
		ID       int64   `json:"id"`
		Redacted int     `json:"redacted"`
		Deleted  []int64 `json:"deleted"`
	}](c, http.MethodPost, "/v1/store", nil, mem)
	if err != nil {
		return 0, err
	}
	mem.Redacted, mem.Supersedes = out.Redacted, out.Deleted
	return out.ID, nil
}

// Get 見 db.Store。
func (c *Client) Get(id int64) (*db.Memory, error) {
	return call[*db.Memory](c, http.MethodGet, memoryPath(id), nil, nil)
}

// GetMany 見 db.Store。
func (c *Client) GetMany(ids []int64) ([]db.Memory, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list := strings.ReplaceAll(strings.Trim(fmt.Sprint(ids), "[]"), " ", ",")
	return call[[]db.Memory](c, http.MethodGet, "/v1/memories", params("ids", list), nil)
}

// Timeline 見 db.Store。
func (c *Client) Timeline(id int64, before, after int) ([]db.Memory, error) {
	return call[[]db.Memory](c, http.MethodGet, memoryPath(id)+"/timeline",
		params("before", strconv.Itoa(before), "after", strconv.Itoa(after)), nil)
}

// Update 見 db.Store。
func (c *Client) Update(id int64, content string) error {
	_, err := call[any](c, http.MethodPut, memoryPath(id), nil, map[string]string{"content": content})
	return err
}

// Delete 見 db.Store。
func (c *Client) Delete(id int64) error {
	_, err := call[any](c, http.MethodDelete, memoryPath(id), nil, nil)
	return err
}

// List 見 db.Store。
func (c *Client) List(opts db.ListOptions) ([]db.Memory, error) {
	return call[[]db.Memory](c, http.MethodGet, "/v1/list",
		params("type", opts.Type, "since", opts.Since, "limit", limitParam(opts.Limit)), nil)
}

// Search 見 db.Store。
func (c *Client) Search(opts db.SearchOptions) ([]db.SearchResult, error) {
	q := params("type", opts.Type, "since", opts.Since, "until", opts.Until, "limit", limitParam(opts.Limit))
	q.Set("q", opts.Query)
	return call[[]db.SearchResult](c, http.MethodGet, "/v1/search", q, nil)
}

// Stats 見 db.Store。
func (c *Client) Stats() (*db.Stats, error) {
	return call[*db.Stats](c, http.MethodGet, "/v1/stats", nil, nil)
}

// Context 見 db.Store；回應是純文字，不是 JSON。
func (c *Client) Context(opts db.ContextOptions) (string, error) {
	q := params("type", opts.Type, "project", opts.Project, "limit", limitParam(opts.Limit))
	if opts.Full {
		q.Set("full", "1")
	}
	status, data, err := c.send(http.MethodGet, "/v1/context", q, nil)
	if err == nil && status >= 300 {
		err = fmt.Errorf("remote: unexpected status %d: %s", status, data)
	}
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// ExportAll 見 db.Store。
func (c *Client) ExportAll() ([]db.Memory, error) {
	return call[[]db.Memory](c, http.MethodGet, "/v1/export", nil, nil)
}

// ImportBatch 見 db.Store。
func (c *Client) ImportBatch(memories []db.Memory) (int, error) {
	out, err := call[map[string]int](c, http.MethodPost, "/v1/import", nil, memories)
	return out["imported"], err
}

// Close 遠端 Client 沒有本機連線需要關閉。
func (c *Client) Close() error {
	return nil
}
