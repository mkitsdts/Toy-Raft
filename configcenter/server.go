package configcenter

import (
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"

	"nexus/raft"
)

const maxBodySize = 1 << 20 // 1 MiB

//go:embed web
var webFS embed.FS

// principal is the authenticated caller: either the admin (master token) or a
// role whose token grants read access to a fixed set of namespaces.
type principal struct {
	admin      bool
	role       *Role
	namespaces map[string]bool // role tokens: granted namespaces
}

func (p *principal) canRead(namespace string) bool {
	return p.admin || p.namespaces[namespace]
}

type Server struct {
	store *Store
	token string
	raft  RaftApplier
}

// RaftApplier is the subset of *raft.RaftNode used by the HTTP layer to route
// configuration writes through the replicated log and to redirect clients to
// the current leader. It may be left unset in tests, in which case writes go
// straight to the local store.
type RaftApplier interface {
	Apply(cmd raft.Command) (int, error)
	IsLeader() bool
	Leader() string
	ProbePeer(addr string) bool
}

type nodeRequest struct {
	IP   string `json:"ip"`
	Port string `json:"port"`
}

type registerRequest struct {
	Namespace string `json:"namespace"`
	Key       string `json:"key"`
	Value     string `json:"value"`
	Format    string `json:"format"`
}

type roleRequest struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Namespaces  []string `json:"namespaces"`
}

type namespaceRequest struct {
	Name string `json:"name"`
}

type secretRequest struct {
	Token string `json:"token"`
}

func NewServer(store *Store, token string) *Server {
	return &Server{store: store, token: token}
}

// SetRaft wires the running Raft node so configuration writes are replicated.
func (s *Server) SetRaft(r RaftApplier) { s.raft = r }

func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// API. 挂到独立的子 mux 上，再统一套一层 CORS：Web 界面可能由某个节点
	// 提供，而写请求必须发给 leader（不同端口就是不同源）。
	api := http.NewServeMux()
	api.Handle("GET /api/v1/whoami", s.auth(http.HandlerFunc(s.handleWhoami)))
	api.Handle("GET /api/v1/leader", s.auth(http.HandlerFunc(s.handleLeader)))
	api.Handle("GET /api/v1/configs", s.auth(http.HandlerFunc(s.handleListConfigs)))
	api.Handle("POST /api/v1/configs", s.auth(s.requireAdmin(http.HandlerFunc(s.handleCreateConfig))))
	api.Handle("GET /api/v1/configs/{namespace}/{key}", s.auth(http.HandlerFunc(s.handleGetConfig)))
	api.Handle("DELETE /api/v1/configs/{namespace}/{key}", s.auth(s.requireAdmin(http.HandlerFunc(s.handleDeleteConfig))))
	api.Handle("GET /api/v1/namespaces", s.auth(http.HandlerFunc(s.handleListNamespaces)))
	api.Handle("POST /api/v1/namespaces", s.auth(s.requireAdmin(http.HandlerFunc(s.handleCreateNamespace))))
	api.Handle("DELETE /api/v1/namespaces/{name}", s.auth(s.requireAdmin(http.HandlerFunc(s.handleDeleteNamespace))))
	api.Handle("GET /api/v1/roles", s.auth(s.requireAdmin(http.HandlerFunc(s.handleListRoles))))
	api.Handle("POST /api/v1/roles", s.auth(s.requireAdmin(http.HandlerFunc(s.handleCreateRole))))
	api.Handle("PUT /api/v1/roles/{id}", s.auth(s.requireAdmin(http.HandlerFunc(s.handleUpdateRole))))
	api.Handle("DELETE /api/v1/roles/{id}", s.auth(s.requireAdmin(http.HandlerFunc(s.handleDeleteRole))))
	api.Handle("POST /api/v1/roles/{id}/rotate", s.auth(s.requireAdmin(http.HandlerFunc(s.handleRotateRole))))
	api.Handle("GET /api/v1/nodes", s.auth(s.requireAdmin(http.HandlerFunc(s.handleListNodes))))
	api.Handle("POST /api/v1/nodes", s.auth(s.requireAdmin(http.HandlerFunc(s.handleRegisterNode))))
	api.Handle("DELETE /api/v1/nodes/{id}", s.auth(s.requireAdmin(http.HandlerFunc(s.handleDeleteNode))))
	api.Handle("PUT /api/v1/secret", s.auth(s.requireAdmin(http.HandlerFunc(s.handleUpdateSecret))))

	mux.Handle("/api/", cors(api))

	// Frontend (embedded single-page app)
	assets, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	// 静态资源 / 前端页面。用无方法的 "/" 而不是 "GET /"，否则和
	// "/api/" 方法集不同但路径更宽，Go 1.22 的 ServeMux 会判定为冲突。
	mux.Handle("/", http.FileServer(http.FS(assets)))
}

// cors lets the embedded web UI, served by whatever node the browser happens to
// open, call the API of the node that is currently the Raft leader (a different
// port is a different origin). Preflight requests are answered before auth so
// the browser's OPTIONS probe never needs the Auth header.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Vary", "Origin")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Auth, Content-Type")
			h.Set("Access-Control-Expose-Headers", "Location, X-Raft-Leader")
			h.Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- whoami -----------------------------------------------------------------

// GET /api/v1/whoami reports what the presented token can do.
func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if p.admin {
		writeJSON(w, http.StatusOK, map[string]any{"type": "admin"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"type": "role",
		"role": map[string]any{
			"id":          p.role.ID,
			"name":        p.role.Name,
			"description": p.role.Description,
		},
		"namespaces": roleNamespaceNames(p.role),
	})
}

// GET /api/v1/leader reports the address of the current Raft leader so a web UI
// served by a follower can send its write requests straight to the leader
// instead of relying on a cross-origin 307 redirect (browsers drop the custom
// Auth header when following it).
func (s *Server) handleLeader(w http.ResponseWriter, r *http.Request) {
	leader := ""
	if s.raft != nil {
		leader = raft.PeerAddress(s.raft.Leader())
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"leader":    leader,
		"is_leader": s.raftLeader(),
	})
}

// ---- configurations ---------------------------------------------------------

// GET /api/v1/configs?namespace=x lists configurations. Role tokens only ever
// see configurations inside their granted namespaces.
func (s *Server) handleListConfigs(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	namespace := strings.TrimSpace(r.URL.Query().Get("namespace"))

	var filter []string // nil 表示全部命名空间
	if namespace != "" {
		if !p.canRead(namespace) {
			writeError(w, http.StatusForbidden, "token has no access to namespace "+strconv.Quote(namespace))
			return
		}
		filter = []string{namespace}
	} else if !p.admin {
		// 角色 token 无过滤条件时，只能看到其授权的命名空间
		filter = roleNamespaceNames(p.role)
	}

	configs, err := s.store.ListConfigs(filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list configurations")
		return
	}
	writeJSON(w, http.StatusOK, configs)
}

// POST /api/v1/configs registers or updates a configuration. Admin only.
func (s *Server) handleCreateConfig(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req registerRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.Namespace = strings.TrimSpace(req.Namespace)
	req.Key = strings.TrimSpace(req.Key)
	req.Format = strings.ToLower(strings.TrimSpace(req.Format))
	if req.Namespace == "" || req.Key == "" {
		writeError(w, http.StatusBadRequest, "namespace and key are required")
		return
	}

	// Validate before proposing so an invalid value never enters the log.
	if err := ValidateFormat(req.Format, req.Value); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if s.raft != nil {
		// Replicate the write through Raft; the state machine performs the
		// actual store.Put on every node once the entry is committed.
		cmd, err := newCommand(OpConfigPut, configPutPayload{
			Namespace: req.Namespace, Key: req.Key, Value: req.Value, Format: req.Format,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode configuration command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled && !committed {
			return
		}
	} else if _, err := s.store.Put(req.Namespace, req.Key, req.Value, req.Format); err != nil {
		if errors.Is(err, ErrInvalidFormat) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to save configuration")
		return
	}

	configuration, err := s.store.Get(req.Namespace, req.Key)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load saved configuration")
		return
	}
	writeJSON(w, http.StatusOK, configuration)
}

// GET /api/v1/configs/{namespace}/{key} sends the requested configuration.
// Role tokens may only read inside their granted namespaces.
func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	namespace, key := r.PathValue("namespace"), r.PathValue("key")
	if !principalFrom(r).canRead(namespace) {
		writeError(w, http.StatusForbidden, "token has no access to namespace "+strconv.Quote(namespace))
		return
	}

	configuration, err := s.store.Get(namespace, key)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "configuration not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to read configuration")
		return
	}
	writeJSON(w, http.StatusOK, configuration)
}

// DELETE /api/v1/configs/{namespace}/{key} removes a configuration. Admin only.
func (s *Server) handleDeleteConfig(w http.ResponseWriter, r *http.Request) {
	namespace, key := r.PathValue("namespace"), r.PathValue("key")

	if s.raft != nil {
		cmd, err := newCommand(OpConfigDelete, configDeletePayload{Namespace: namespace, Key: key})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode delete command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
	}

	if err := s.store.Delete(namespace, key); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "configuration not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete configuration")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// redirectToLeader responds with a 307 pointing at the current Raft leader when
// err is a *raft.NotLeaderError. It reports whether it wrote a response.
func (s *Server) redirectToLeader(w http.ResponseWriter, r *http.Request, err error) bool {
	var notLeader *raft.NotLeaderError
	if !errors.As(err, &notLeader) {
		return false
	}
	leader := notLeader.Leader
	if leader == "" && s.raft != nil {
		leader = s.raft.Leader()
	}
	if leader == "" {
		writeError(w, http.StatusServiceUnavailable, "no Raft leader elected yet, retry shortly")
		return true
	}
	address := raft.PeerAddress(leader)
	w.Header().Set("Location", "http://"+address+r.URL.RequestURI())
	w.Header().Set("X-Raft-Leader", address)
	writeJSON(w, http.StatusTemporaryRedirect, map[string]string{"error": "not leader", "leader": address})
	return true
}

// replicate proposes cmd through the Raft log. It returns (handled, committed).
// When handled is true a response has been written and the caller must return.
// When committed is true the command was applied to the local state machine.
// When no Raft node is wired (tests) it returns (false, false) so the caller can
// fall back to a direct local write.
func (s *Server) replicate(w http.ResponseWriter, r *http.Request, cmd raft.Command) (handled, committed bool) {
	if s.raft == nil {
		return false, false
	}
	if _, err := s.raft.Apply(cmd); err != nil {
		if s.redirectToLeader(w, r, err) {
			return true, false
		}
		writeError(w, http.StatusServiceUnavailable, "failed to replicate command: "+err.Error())
		return true, false
	}
	return true, true
}

// raftLeader reports whether this node is the current Raft leader. It is used to
// decide whether the local store is authoritative enough for existence checks.
func (s *Server) raftLeader() bool { return s.raft != nil && s.raft.IsLeader() }

// ---- namespaces -------------------------------------------------------------

// GET /api/v1/namespaces lists namespaces visible to the caller.
func (s *Server) handleListNamespaces(w http.ResponseWriter, r *http.Request) {
	p := principalFrom(r)
	if !p.admin {
		writeJSON(w, http.StatusOK, roleNamespaceNames(p.role))
		return
	}
	namespaces, err := s.store.ListNamespaces()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list namespaces")
		return
	}
	writeJSON(w, http.StatusOK, namespaces)
}

// POST /api/v1/namespaces creates a namespace. Admin only. Namespaces are also
// created implicitly by replicated config/role commands.
func (s *Server) handleCreateNamespace(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req namespaceRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	if s.raft != nil {
		cmd, err := newCommand(OpNamespaceCreate, namespacePayload{Name: req.Name})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode namespace command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name})
			}
			return
		}
	}

	if err := s.store.CreateNamespace(req.Name); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create namespace")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": req.Name})
}

// DELETE /api/v1/namespaces/{name} removes a namespace, its configurations and
// any role grants referencing it. Admin only.
func (s *Server) handleDeleteNamespace(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if s.raft != nil {
		cmd, err := newCommand(OpNamespaceDelete, namespacePayload{Name: name})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode namespace command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
	}

	if err := s.store.DeleteNamespace(name); errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "namespace not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete namespace")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- roles (admin only) -----------------------------------------------------

func (s *Server) handleListRoles(w http.ResponseWriter, r *http.Request) {
	roles, err := s.store.ListRoles()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list roles")
		return
	}
	writeJSON(w, http.StatusOK, roles)
}

func (s *Server) handleCreateRole(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req roleRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	if s.raft != nil {
		token, err := newToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to generate role token")
			return
		}
		cmd, err := newCommand(OpRoleCreate, roleCreatePayload{
			Name: req.Name, Description: req.Description, Token: token, Namespaces: req.Namespaces,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode role command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if !committed {
				return
			}
			role, err := s.store.RoleByName(req.Name)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to load created role")
				return
			}
			writeJSON(w, http.StatusCreated, role)
			return
		}
	}

	role, err := s.store.CreateRole(req.Name, req.Description, req.Namespaces)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create role")
		return
	}
	writeJSON(w, http.StatusCreated, role)
}

func (s *Server) handleUpdateRole(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid role id")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req roleRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}

	if s.raftLeader() {
		if _, err := s.store.RoleByID(uint(id)); errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "role not found")
			return
		}
	}
	if s.raft != nil {
		cmd, err := newCommand(OpRoleUpdate, roleUpdatePayload{
			ID: uint(id), Name: req.Name, Description: req.Description, Namespaces: req.Namespaces,
		})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode role command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if !committed {
				return
			}
			role, err := s.store.RoleByID(uint(id))
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to load updated role")
				return
			}
			writeJSON(w, http.StatusOK, role)
			return
		}
	}

	role, err := s.store.UpdateRole(uint(id), req.Name, req.Description, req.Namespaces)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "role not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update role")
		return
	}
	writeJSON(w, http.StatusOK, role)
}

func (s *Server) handleDeleteRole(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid role id")
		return
	}
	if s.raftLeader() {
		if _, err := s.store.RoleByID(uint(id)); errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "role not found")
			return
		}
	}
	if s.raft != nil {
		cmd, err := newCommand(OpRoleDelete, roleDeletePayload{ID: uint(id)})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode role command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
	}
	if err := s.store.DeleteRole(uint(id)); err != nil {
		if errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "role not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete role")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// POST /api/v1/roles/{id}/rotate generates a fresh token for the role.
func (s *Server) handleRotateRole(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid role id")
		return
	}
	if s.raftLeader() {
		if _, err := s.store.RoleByID(uint(id)); errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "role not found")
			return
		}
	}
	if s.raft != nil {
		token, err := newToken()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to generate role token")
			return
		}
		cmd, err := newCommand(OpRoleRotate, roleRotatePayload{ID: uint(id), Token: token})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode role command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if !committed {
				return
			}
			role, err := s.store.RoleByID(uint(id))
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to load role")
				return
			}
			writeJSON(w, http.StatusOK, role)
			return
		}
	}

	role, err := s.store.RotateRoleToken(uint(id))
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "role not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to rotate token")
		return
	}
	writeJSON(w, http.StatusOK, role)
}

// ---- raft nodes (admin only) ------------------------------------------------

// GET /api/v1/nodes lists the registered Raft cluster members.
func (s *Server) handleListNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := s.store.ListNodes()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list nodes")
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

// POST /api/v1/nodes dynamically registers a Raft node (ip + port). The running
// Raft node receives the updated peer list through the registrar.
func (s *Server) handleRegisterNode(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req nodeRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.IP = strings.TrimSpace(req.IP)
	req.Port = strings.TrimSpace(req.Port)
	if req.IP == "" || req.Port == "" {
		writeError(w, http.StatusBadRequest, "ip and port are required")
		return
	}
	if err := validatePort(req.Port); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.raft != nil {
		// Registration is idempotent: an address that is already registered is
		// returned as-is without proposing a new command.
		if node, err := s.store.NodeByAddress(req.IP, req.Port); err == nil {
			writeJSON(w, http.StatusOK, node)
			return
		} else if !errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "failed to look up node")
			return
		}
		// Bring the new node up to date before adding it, so a dead address is
		// rejected instead of being committed into the peer set. Followers skip
		// this and let Apply redirect to the leader.
		if s.raftLeader() && !s.raft.ProbePeer(net.JoinHostPort(req.IP, req.Port)) {
			writeError(w, http.StatusServiceUnavailable, "node is not reachable yet; start it and retry")
			return
		}
		cmd, err := newCommand(OpNodeRegister, nodeRegisterPayload{IP: req.IP, Port: req.Port})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode node command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if !committed {
				return
			}
			node, err := s.store.NodeByAddress(req.IP, req.Port)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "failed to load registered node")
				return
			}
			writeJSON(w, http.StatusOK, node)
			return
		}
	}

	node, err := s.store.RegisterNode(req.IP, req.Port)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to register node")
		return
	}
	writeJSON(w, http.StatusOK, node)
}

// DELETE /api/v1/nodes/{id} removes a registered node and refreshes the peer list.
func (s *Server) handleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseUint(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid node id")
		return
	}
	if s.raftLeader() {
		if _, err := s.store.NodeByID(uint(id)); errors.Is(err, ErrNotFound) {
			writeError(w, http.StatusNotFound, "node not found")
			return
		}
	}
	if s.raft != nil {
		cmd, err := newCommand(OpNodeDelete, nodeDeletePayload{ID: uint(id)})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode node command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				w.WriteHeader(http.StatusNoContent)
			}
			return
		}
	}
	if err := s.store.DeleteNode(uint(id)); errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, "node not found")
		return
	} else if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete node")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// PUT /api/v1/secret rotates the cluster admin token through Raft so every node
// persists and immediately accepts the new password. Admin only.
func (s *Server) handleUpdateSecret(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	defer r.Body.Close()
	var req secretRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" {
		writeError(w, http.StatusBadRequest, "token is required")
		return
	}

	if s.raft != nil {
		cmd, err := newCommand(OpAdminTokenUpdate, adminTokenPayload{Token: req.Token})
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to encode secret command")
			return
		}
		if handled, committed := s.replicate(w, r, cmd); handled {
			if committed {
				writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			}
			return
		}
	}

	if err := s.store.SetAuthToken(req.Token); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update admin token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func validatePort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return errors.New("port must be a number between 1 and 65535")
	}
	return nil
}

// ---- auth -------------------------------------------------------------------

type principalContextKey struct{}

func (s *Server) adminToken() string {
	if s.store != nil {
		if token := s.store.CachedAuthToken(); token != "" {
			return token
		}
	}
	return s.token
}

// auth resolves the Auth header: the master token grants full access, a role
// token grants read access to that role's namespaces only.
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provided := strings.TrimSpace(r.Header.Get("Auth"))
		if provided == "" {
			writeError(w, http.StatusUnauthorized, "invalid or missing Auth header")
			return
		}
		if subtle.ConstantTimeCompare([]byte(provided), []byte(s.adminToken())) == 1 {
			next.ServeHTTP(w, withPrincipal(r, &principal{admin: true}))
			return
		}
		role, err := s.store.RoleByToken(provided)
		if err != nil {
			writeError(w, http.StatusUnauthorized, "invalid or missing Auth header")
			return
		}
		granted := make(map[string]bool, len(role.Namespaces))
		for _, ns := range role.Namespaces {
			granted[ns.Name] = true
		}
		next.ServeHTTP(w, withPrincipal(r, &principal{role: role, namespaces: granted}))
	})
}

// requireAdmin rejects role tokens; only the master token may pass.
func (s *Server) requireAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !principalFrom(r).admin {
			writeError(w, http.StatusForbidden, "admin token required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func withPrincipal(r *http.Request, p *principal) *http.Request {
	ctx := contextWithPrincipal(r, p)
	return r.WithContext(ctx)
}

// ---- helpers ----------------------------------------------------------------

func roleNamespaceNames(role *Role) []string {
	names := make([]string, 0, len(role.Namespaces))
	for _, ns := range role.Namespaces {
		names = append(names, ns.Name)
	}
	return names
}

func decodeJSON(r *http.Request, v any) error {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("multiple JSON values")
	}
	return nil
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
