// Package manager is the manager side of SwarmPilot. The prototype keeps
// everything in memory.
package manager

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wolverinoid/swarmpilot/internal/compose"
	"github.com/Wolverinoid/swarmpilot/internal/protocol"
)

// Config of the manager. Zero durations get the defaults.
type Config struct {
	APIToken    string
	AgentTokens map[string]string // cluster id -> token

	PollWait     time.Duration // longest long poll, below OfflineAfter
	OfflineAfter time.Duration
	Redeliver    time.Duration // a delivered command without a status is sent again
	TTL          time.Duration // of a command nobody picked up
}

type cluster struct {
	swarmID  string
	session  string
	lastSeen time.Time
}

type command struct {
	protocol.Command
	cluster   string
	state     string
	message   string
	created   time.Time
	delivered time.Time
	bodyHash  [32]byte
}

// Server serves the public and the agent API.
type Server struct {
	cfg Config

	mu       sync.Mutex
	clusters map[string]*cluster
	commands []*command // in creation order
	byKey    map[string]*command
}

// New returns a server with the given config.
func New(cfg Config) (*Server, error) {
	if cfg.APIToken == "" || len(cfg.AgentTokens) == 0 {
		return nil, errors.New("API token and agent tokens are required")
	}
	for p, def := range map[*time.Duration]time.Duration{
		&cfg.PollWait: 20 * time.Second, &cfg.OfflineAfter: 30 * time.Second,
		&cfg.Redeliver: 15 * time.Second, &cfg.TTL: 10 * time.Minute,
	} {
		if *p == 0 {
			*p = def
		}
	}
	s := &Server{cfg: cfg, clusters: map[string]*cluster{}, byKey: map[string]*command{}}
	for id, token := range cfg.AgentTokens {
		if token == "" {
			return nil, errors.New("empty agent token of cluster " + id)
		}
		s.clusters[id] = &cluster{}
	}
	return s, nil
}

// Register adds the API routes.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/clusters/{cluster}/stacks/{stack}/deployments", s.api(s.deploy))
	mux.HandleFunc("GET /api/v1/deployments/{id}", s.api(s.deployment))
	mux.HandleFunc("POST "+protocol.Prefix+"/session", s.agent(s.session))
	mux.HandleFunc("GET "+protocol.Prefix+"/commands", s.agent(s.poll))
	mux.HandleFunc("POST "+protocol.Prefix+"/commands/{id}/status", s.agent(s.status))
}

func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, code int, errCode, detail string) {
	reply(w, code, protocol.Error{Code: errCode, Detail: detail})
}

func bearer(r *http.Request) string {
	token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return token
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (s *Server) api(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !same(bearer(r), s.cfg.APIToken) {
			fail(w, http.StatusUnauthorized, "unauthorized", "")
			return
		}
		next(w, r)
	}
}

func (s *Server) agent(next func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for id, token := range s.cfg.AgentTokens {
			if same(bearer(r), token) {
				next(w, r, id)
				return
			}
		}
		fail(w, http.StatusUnauthorized, "unauthorized", "")
	}
}

func (s *Server) online(c *cluster) bool {
	return c.session != "" && time.Since(c.lastSeen) < s.cfg.OfflineAfter
}

// checkSession must be called with the lock held.
func (s *Server) checkSession(r *http.Request, c *cluster) string {
	switch got := r.Header.Get(protocol.SessionHeader); {
	case c.session == "":
		return protocol.ErrNoSession // the manager was restarted
	case got != c.session:
		return protocol.ErrSuperseded
	}
	c.lastSeen = time.Now()
	return ""
}

func (s *Server) session(w http.ResponseWriter, r *http.Request, id string) {
	var req protocol.SessionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.SwarmID == "" {
		fail(w, http.StatusBadRequest, "bad_request", "swarmId is required")
		return
	}
	known := map[string]bool{}
	for _, cmd := range req.Commands {
		known[cmd] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.clusters[id]
	if c.swarmID != "" && c.swarmID != req.SwarmID {
		fail(w, http.StatusConflict, protocol.ErrWrongSwarm, "token belongs to another swarm")
		return
	}
	c.swarmID, c.session, c.lastSeen = req.SwarmID, rand.Text(), time.Now()
	for _, cmd := range s.commands {
		if cmd.cluster == id && !known[cmd.ID] && (cmd.state == protocol.Delivered || cmd.state == protocol.Running) {
			cmd.state = protocol.Queued
		}
	}
	reply(w, http.StatusOK, protocol.SessionResponse{SessionID: c.session, PollWaitSeconds: int(s.cfg.PollWait.Seconds())})
}

// next returns the commands to send now: one in flight per resource.
func (s *Server) next(id string) []protocol.Command {
	var out []protocol.Command
	busy := map[string]bool{}
	for _, cmd := range s.commands {
		if cmd.cluster != id || protocol.Final(cmd.state) {
			continue
		}
		if cmd.state == protocol.Queued && time.Since(cmd.created) > s.cfg.TTL {
			s.finish(cmd, protocol.Expired, "not picked up in time")
			continue
		}
		if busy[cmd.ResourceKey] {
			continue
		}
		busy[cmd.ResourceKey] = true
		if cmd.state == protocol.Queued || cmd.state == protocol.Delivered && time.Since(cmd.delivered) >= s.cfg.Redeliver {
			cmd.state, cmd.delivered = protocol.Delivered, time.Now()
			out = append(out, cmd.Command)
		}
	}
	return out
}

func (s *Server) poll(w http.ResponseWriter, r *http.Request, id string) {
	deadline := time.After(s.cfg.PollWait)
	tick := time.NewTicker(min(200*time.Millisecond, s.cfg.PollWait))
	defer tick.Stop()
	s.mu.Lock()
	code := s.checkSession(r, s.clusters[id])
	s.mu.Unlock()
	for expired := false; ; {
		if code != "" {
			fail(w, http.StatusConflict, code, "")
			return
		}
		s.mu.Lock()
		var out []protocol.Command
		// a superseded poll must not take commands
		if r.Header.Get(protocol.SessionHeader) != s.clusters[id].session {
			code = protocol.ErrSuperseded
		} else if r.Context().Err() == nil {
			out = s.next(id)
		}
		s.mu.Unlock()
		if code != "" {
			continue
		}
		if len(out) > 0 || expired {
			reply(w, http.StatusOK, protocol.Commands{Commands: out})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline:
			expired = true
		case <-tick.C:
		}
	}
}

// finish drops the payload: env must not outlive the command.
func (s *Server) finish(cmd *command, state, message string) {
	cmd.state, cmd.message, cmd.Deploy = state, message, protocol.DeployStack{}
}

// status is accepted from any session: results may come after a reconnect.
func (s *Server) status(w http.ResponseWriter, r *http.Request, id string) {
	var st protocol.Status
	if err := json.NewDecoder(r.Body).Decode(&st); err != nil ||
		(st.State != protocol.Running && st.State != protocol.Succeeded && st.State != protocol.Failed) {
		fail(w, http.StatusBadRequest, "bad_request", "unknown state")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cmd := s.find(r.PathValue("id"))
	if cmd == nil || cmd.cluster != id {
		fail(w, http.StatusNotFound, "not_found", "")
		return
	}
	if r.Header.Get(protocol.SessionHeader) == s.clusters[id].session {
		s.clusters[id].lastSeen = time.Now()
	}
	switch {
	case protocol.Final(cmd.state): // repeated report
	case protocol.Final(st.State):
		s.finish(cmd, st.State, st.Message)
	default:
		cmd.state, cmd.message = st.State, st.Message
	}
	reply(w, http.StatusOK, struct{}{})
}

func (s *Server) find(id string) *command {
	for _, cmd := range s.commands {
		if cmd.ID == id {
			return cmd
		}
	}
	return nil
}

// Deployment is the public view of a deploy command.
type Deployment struct {
	ID      string `json:"id"`
	Cluster string `json:"cluster"`
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

func (s *Server) view(cmd *command) Deployment {
	state := cmd.state
	if (state == protocol.Delivered || state == protocol.Running) && !s.online(s.clusters[cmd.cluster]) {
		state = protocol.Unknown
	}
	return Deployment{ID: cmd.ID, Cluster: cmd.cluster, State: state, Message: cmd.message}
}

func (s *Server) deploy(w http.ResponseWriter, r *http.Request) {
	clusterID, stack, key := r.PathValue("cluster"), r.PathValue("stack"), r.Header.Get("Idempotency-Key")
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	var req struct {
		Compose string            `json:"compose"`
		Env     map[string]string `json:"env"`
	}
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.DisallowUnknownFields()
	if err == nil {
		err = dec.Decode(&req)
	}
	if err != nil || key == "" {
		fail(w, http.StatusBadRequest, "bad_request", "need Idempotency-Key and {compose, env}")
		return
	}
	hash := sha256.Sum256(append([]byte(stack+"\x00"), body...))

	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.clusters[clusterID]
	if !ok {
		fail(w, http.StatusNotFound, "not_found", "no such cluster")
		return
	}
	// a repeat is answered even while the cluster is offline
	if old, ok := s.byKey[clusterID+"\x00"+key]; ok {
		if old.bodyHash != hash {
			fail(w, http.StatusConflict, "idempotency_conflict", "key was used with another request")
			return
		}
		reply(w, http.StatusAccepted, s.view(old))
		return
	}
	if !s.online(c) {
		fail(w, http.StatusServiceUnavailable, "cluster_offline", "")
		return
	}
	if _, err := compose.Load([]byte(req.Compose), req.Env); err != nil {
		fail(w, http.StatusUnprocessableEntity, "invalid_compose", err.Error())
		return
	}
	cmd := &command{
		Command: protocol.Command{
			ID: rand.Text(), Type: protocol.TypeDeployStack, ResourceKey: "stack/" + stack,
			TTLSeconds: int(s.cfg.TTL.Seconds()),
			Deploy:     protocol.DeployStack{Stack: stack, Compose: req.Compose, Env: req.Env},
		},
		cluster: clusterID, state: protocol.Queued, created: time.Now(), bodyHash: hash,
	}
	s.commands = append(s.commands, cmd)
	s.byKey[clusterID+"\x00"+key] = cmd
	reply(w, http.StatusAccepted, s.view(cmd))
}

// deployment returns the state; with ?wait= it blocks until the state is final.
func (s *Server) deployment(w http.ResponseWriter, r *http.Request) {
	wait, _ := time.ParseDuration(r.URL.Query().Get("wait"))
	deadline := time.After(min(wait, time.Minute))
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for expired := wait <= 0; ; {
		s.mu.Lock()
		cmd := s.find(r.PathValue("id"))
		var d Deployment
		if cmd != nil {
			d = s.view(cmd)
		}
		s.mu.Unlock()
		if cmd == nil {
			fail(w, http.StatusNotFound, "not_found", "")
			return
		}
		if expired || protocol.Final(d.State) {
			reply(w, http.StatusOK, d)
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline:
			expired = true
		case <-tick.C:
		}
	}
}
