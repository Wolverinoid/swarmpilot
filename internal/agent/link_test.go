package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wolverinoid/swarmpilot/internal/manager"
	"github.com/Wolverinoid/swarmpilot/internal/protocol"
)

const file = "version: \"3.8\"\nservices:\n  a:\n    image: nginx\n"

type fakeSwarm struct {
	mu      sync.Mutex
	deploys int
	block   chan struct{}
}

func (f *fakeSwarm) SwarmID(context.Context) (string, error) { return "swarm-1", nil }

func (f *fakeSwarm) DeployStack(context.Context, protocol.DeployStack) error {
	f.mu.Lock()
	f.deploys++
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	return nil
}

func (f *fakeSwarm) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deploys
}

// flaky loses responses (the manager has handled the request) or the whole link.
type flaky struct {
	mu   sync.Mutex
	lose map[string]int // path suffix -> responses with a body to drop
	down bool
}

func (f *flaky) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		return nil, errors.New("link down")
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for suffix, n := range f.lose {
		// an empty long poll answer is shorter than this
		if n > 0 && strings.HasSuffix(r.URL.Path, suffix) && (suffix != "/commands" || resp.ContentLength > 30) {
			f.lose[suffix] = n - 1
			_ = resp.Body.Close()
			return nil, errors.New("response lost")
		}
	}
	return resp, nil
}

func (f *flaky) set(down bool) {
	f.mu.Lock()
	f.down = down
	f.mu.Unlock()
}

type rig struct {
	t     *testing.T
	url   string
	swarm *fakeSwarm
	link  *flaky
}

func newRig(t *testing.T, swarm *fakeSwarm, link *flaky) *rig {
	m, err := manager.New(manager.Config{
		APIToken: "api", AgentTokens: map[string]string{"prod": "agent"},
		PollWait: 50 * time.Millisecond, OfflineAfter: 500 * time.Millisecond, Redeliver: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	m.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	a, err := New(Config{
		ManagerURL: srv.URL, Token: "agent", Journal: filepath.Join(t.TempDir(), "journal.json"),
		Client: &http.Client{Transport: link}, Retry: 20 * time.Millisecond,
	}, swarm)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return &rig{t: t, url: srv.URL, swarm: swarm, link: link}
}

func (r *rig) request(method, path, key, body string) (int, manager.Deployment) {
	req, err := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer api")
	req.Header.Set("Idempotency-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var d manager.Deployment
	_ = json.NewDecoder(resp.Body).Decode(&d)
	return resp.StatusCode, d
}

func (r *rig) deploy(key, compose string) (int, manager.Deployment) {
	body, _ := json.Marshal(map[string]string{"compose": compose})
	return r.request(http.MethodPost, "/api/v1/clusters/prod/stacks/s/deployments", key, string(body))
}

// start retries until the agent is connected.
func (r *rig) start(key string) string {
	var id string
	r.until("deploy accepted", func() bool {
		code, d := r.deploy(key, file)
		id = d.ID
		return code == http.StatusAccepted
	})
	return id
}

func (r *rig) state(id string) string {
	_, d := r.request(http.MethodGet, "/api/v1/deployments/"+id, "", "")
	return d.State
}

func (r *rig) until(what string, ok func() bool) {
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			r.t.Fatal("timeout: " + what)
		}
	}
}

func (r *rig) succeeded(id string) {
	r.until("succeeded", func() bool { return r.state(id) == protocol.Succeeded })
	time.Sleep(300 * time.Millisecond) // room for wrong redeliveries
	if n := r.swarm.count(); n != 1 {
		r.t.Fatalf("executed %d times", n)
	}
}

func TestDeployAndRepeat(t *testing.T) {
	r := newRig(t, &fakeSwarm{}, &flaky{})
	id := r.start("k1")
	r.succeeded(id)
	if code, d := r.deploy("k1", file); code != http.StatusAccepted || d.ID != id {
		t.Fatalf("repeat: %d %+v", code, d)
	}
	if code, _ := r.deploy("k1", file+"# changed\n"); code != http.StatusConflict {
		t.Fatalf("same key, other body: %d", code)
	}
	if code, _ := r.deploy("k2", "nonsense: ["); code != http.StatusUnprocessableEntity {
		t.Fatalf("bad compose: %d", code)
	}
}

func TestLostDelivery(t *testing.T) {
	r := newRig(t, &fakeSwarm{}, &flaky{lose: map[string]int{"/commands": 2}})
	r.succeeded(r.start("k"))
}

func TestLostStatus(t *testing.T) {
	r := newRig(t, &fakeSwarm{}, &flaky{lose: map[string]int{"/status": 3}})
	r.succeeded(r.start("k"))
}

func TestLinkCutWhileRunning(t *testing.T) {
	swarm := &fakeSwarm{block: make(chan struct{})}
	r := newRig(t, swarm, &flaky{})
	id := r.start("k")
	r.until("running", func() bool { return r.state(id) == protocol.Running && swarm.count() == 1 })
	r.link.set(true)
	r.until("unknown", func() bool { return r.state(id) == protocol.Unknown })
	if code, _ := r.deploy("other", file); code != http.StatusServiceUnavailable {
		t.Fatalf("offline cluster: %d", code)
	}
	close(swarm.block) // finishes while offline
	r.link.set(false)
	r.succeeded(id)
}
