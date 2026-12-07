package api

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/tuxbuddy/tuxai-service/internal/diag/catalog"
	"github.com/tuxbuddy/tuxai-service/internal/diag/rag"
	"github.com/tuxbuddy/tuxai-service/internal/diag/task"
)

type Server struct {
	svc             *task.Service
	rag             *rag.Indexer
	maxFile         int64
	allowedRAGRoots []string
	apiToken        string
}

func New(svc *task.Service, ragIdx *rag.Indexer, maxFileBytes int64, apiToken string, allowedRAGRoots []string) (*Server, error) {
	apiToken = strings.TrimSpace(apiToken)
	if apiToken == "" {
		return nil, fmt.Errorf("DIAGLITE_API_TOKEN must be set")
	}
	return &Server{svc: svc, rag: ragIdx, maxFile: maxFileBytes, allowedRAGRoots: allowedRAGRoots, apiToken: apiToken}, nil
}

func (s *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		const prefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) || subtle.ConstantTimeCompare(
			[]byte(strings.TrimSpace(strings.TrimPrefix(auth, prefix))),
			[]byte(s.apiToken),
		) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	// OpenAPI 兼容：创建 / 查询任务
	mux.HandleFunc("POST /v1/tasks", s.authMiddleware(s.handleCreateTask))
	mux.HandleFunc("POST /open/v1/diag/tasks", s.authMiddleware(s.handleOpenCompatCreate))
	mux.HandleFunc("GET /v1/tasks/{id}", s.authMiddleware(s.handleGetTask))
	mux.HandleFunc("GET /open/v1/diag/tasks/{id}", s.authMiddleware(s.handleOpenCompatGet))
	mux.HandleFunc("GET /v1/tasks", s.authMiddleware(s.handleListTasks))
	// 内置诊断工具目录（catalog）
	mux.HandleFunc("GET /v1/catalog", s.authMiddleware(s.handleCatalog))
	mux.HandleFunc("GET /v1/catalog/{id}", s.authMiddleware(s.handleCatalogItem))
	// 组合多个 preset（类似工作流连跑多个 activity）
	mux.HandleFunc("POST /v1/tasks/bundle", s.authMiddleware(s.handleTaskBundle))
	mux.HandleFunc("GET /v1/ansible/inventory-groups", s.authMiddleware(s.handleInventoryGroups))
	// RAG
	mux.HandleFunc("POST /v1/rag/index", s.authMiddleware(s.handleRAGIndex))
	mux.HandleFunc("GET /v1/rag/search", s.authMiddleware(s.handleRAGSearch))
}

type createTaskBody struct {
	IP             string            `json:"ip"`
	Host           string            `json:"host"`
	Targets        []string          `json:"targets"`
	IPs            []string          `json:"ips"`
	InventoryGroup string            `json:"inventory_group"`
	SSHPort        int               `json:"ssh_port"`
	Command        string            `json:"command"`
	Preset         string            `json:"preset"`
	Title          string            `json:"title"`
	Params         map[string]string `json:"params"`
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	s.createTask(w, r, false)
}

// handleOpenCompatCreate 兼容 OpenAPI 网关 JSON 字段（ip + command）。
func (s *Server) handleOpenCompatCreate(w http.ResponseWriter, r *http.Request) {
	s.createTask(w, r, true)
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request, openCompat bool) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req createTaskBody
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := s.svc.Create(task.CreateRequest{
		IP: req.IP, Host: req.Host, Targets: req.Targets, IPs: req.IPs, InventoryGroup: req.InventoryGroup,
		SSHPort: req.SSHPort, Command: req.Command, Preset: req.Preset, Title: req.Title, Params: req.Params,
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if openCompat {
		writeJSON(w, http.StatusCreated, map[string]interface{}{
			"id": t.ID, "status": string(t.Status),
		})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"id": t.ID, "status": string(t.Status), "title": t.Title, "preset_id": t.PresetID,
		"targets": t.Targets, "ip": t.IP,
	})
}

func (s *Server) handleInventoryGroups(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"inventory_groups": s.svc.InventorySnapshot(),
		"per_host_ips":     s.svc.PerHostIPList(),
		"hint":             "请求里只写 ip 时：ansible.user/port/private_key 为默认；若 ip 在 per_host_ips 中则合并该条目的 user/端口/密钥/密码等。POST /v1/tasks 可带 ssh_port 覆盖本任务所有目标的 SSH 端口。inventory_group 为另一套批量列表。",
	})
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request) {
	s.getTask(w, r)
}

func (s *Server) handleOpenCompatGet(w http.ResponseWriter, r *http.Request) {
	s.getTask(w, r)
}

func (s *Server) getTask(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	t, err := s.svc.Get(id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	list, err := s.svc.List(limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": list})
}

// presetQuickRef 仅含常用字段，便于在 catalog 响应中快速对照 preset id。
type presetQuickRef struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Category string `json:"category"`
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	tools := catalog.AllTools()
	refs := make([]presetQuickRef, 0, len(tools))
	for _, t := range tools {
		refs = append(refs, presetQuickRef{
			ID: t.ID, Name: t.Name, Category: t.Category,
		})
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].Category != refs[j].Category {
			return refs[i].Category < refs[j].Category
		}
		return refs[i].ID < refs[j].ID
	})
	payload := map[string]interface{}{
		"message":          "内置诊断预设目录；此处为本地 Ansible 可执行实现",
		"hint":             "创建任务 POST /v1/tasks 时，JSON 字段 preset 填写 preset_quick_ref[].id（与 tools[].id 相同）。",
		"preset_quick_ref": refs,
		"tools":            tools,
	}
	compact := strings.TrimSpace(r.URL.Query().Get("compact")) == "1" ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("compact")), "true")
	if compact {
		writeJSON(w, http.StatusOK, payload)
		return
	}
	writeJSONIndent(w, http.StatusOK, payload, "  ")
}

func (s *Server) handleCatalogItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	t, ok := catalog.ToolByID(id)
	if !ok {
		http.Error(w, "unknown tool id", http.StatusNotFound)
		return
	}
	writeJSONIndent(w, http.StatusOK, t, "  ")
}

type bundleBody struct {
	IP             string            `json:"ip"`
	Host           string            `json:"host"`
	Targets        []string          `json:"targets"`
	IPs            []string          `json:"ips"`
	InventoryGroup string            `json:"inventory_group"`
	SSHPort        int               `json:"ssh_port"`
	Presets        []string          `json:"presets"`
	Title          string            `json:"title"`
	Params         map[string]string `json:"params"`
}

func (s *Server) handleTaskBundle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req bundleBody
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	t, err := s.svc.CreateBundleFull(task.CreateRequest{
		IP: req.IP, Host: req.Host, Targets: req.Targets, IPs: req.IPs, InventoryGroup: req.InventoryGroup,
		SSHPort: req.SSHPort, Params: req.Params, Title: req.Title,
	}, req.Presets)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"id": t.ID, "status": string(t.Status), "title": t.Title, "targets": t.Targets, "ip": t.IP,
	})
}

type indexBody struct {
	Path string `json:"path"`
}

func (s *Server) handleRAGIndex(w http.ResponseWriter, r *http.Request) {
	if s.rag == nil {
		http.Error(w, "rag disabled", http.StatusServiceUnavailable)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req indexBody
	if err := json.Unmarshal(raw, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	path := strings.TrimSpace(req.Path)
	if path == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}
	if err := pathWithinRoots(path, s.allowedRAGRoots); err != nil {
		http.Error(w, "path must be inside a configured RAG corpus directory", http.StatusForbidden)
		return
	}
	n, err := s.rag.IndexPath(path, s.maxFile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"indexed_files": n, "path": path})
}

func pathWithinRoots(path string, roots []string) error {
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	for _, root := range roots {
		resolvedRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(resolvedRoot, resolvedPath)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil
		}
	}
	return fmt.Errorf("path outside configured roots")
}

func (s *Server) handleRAGSearch(w http.ResponseWriter, r *http.Request) {
	if s.rag == nil {
		http.Error(w, "rag disabled", http.StatusServiceUnavailable)
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		http.Error(w, "q required", http.StatusBadRequest)
		return
	}
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	hits, err := s.rag.Search(q, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"hits": hits})
}

func writeJSON(w http.ResponseWriter, code int, v interface{}) {
	writeJSONIndent(w, code, v, "")
}

// writeJSONIndent 当 indent 非空时使用缩进输出（默认 catalog 用便于 curl 阅读）；indent 为空则紧凑一行。
func writeJSONIndent(w http.ResponseWriter, code int, v interface{}, indent string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	if indent == "" {
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(true)
		_ = enc.Encode(v)
		return
	}
	b, err := json.MarshalIndent(v, "", indent)
	if err != nil {
		_, _ = w.Write([]byte(`{"error":"json marshal failed"}` + "\n"))
		return
	}
	_, _ = w.Write(b)
	_, _ = w.Write([]byte("\n"))
}
