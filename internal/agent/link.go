// Package agent is the agent side of SwarmPilot.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Wolverinoid/swarmpilot/internal/protocol"
)

// Executor applies commands to the swarm.
type Executor interface {
	SwarmID(ctx context.Context) (string, error)
	DeployStack(ctx context.Context, d protocol.DeployStack) error
}

// Config of the link to the manager.
type Config struct {
	ManagerURL string
	Token      string
	Journal    string // file
	Client     *http.Client
	Retry      time.Duration // first pause after an error, doubles up to a minute
}

// Agent keeps the session and runs commands.
type Agent struct {
	cfg     Config
	exec    Executor
	journal *journal
	wg      sync.WaitGroup

	mu      sync.Mutex
	session string
	sending sync.Mutex // one report at a time
}

// New reads the journal.
func New(cfg Config, exec Executor) (*Agent, error) {
	if cfg.ManagerURL == "" || cfg.Token == "" {
		return nil, errors.New("manager URL and token are required")
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	if cfg.Retry == 0 {
		cfg.Retry = time.Second
	}
	j, err := openJournal(cfg.Journal)
	if err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
	return &Agent{cfg: cfg, exec: exec, journal: j}, nil
}

type statusError struct {
	code int
	body protocol.Error
}

func (e *statusError) Error() string {
	return fmt.Sprintf("manager: %d %s %s", e.code, e.body.Code, e.body.Detail)
}

func (a *Agent) call(ctx context.Context, timeout time.Duration, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body bytes.Buffer
	if in != nil {
		if err := json.NewEncoder(&body).Encode(in); err != nil {
			return err
		}
	}
	url := strings.TrimRight(a.cfg.ManagerURL, "/") + protocol.Prefix + path
	req, err := http.NewRequestWithContext(ctx, method, url, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.cfg.Token)
	a.mu.Lock()
	req.Header.Set(protocol.SessionHeader, a.session)
	a.mu.Unlock()
	resp, err := a.cfg.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		e := &statusError{code: resp.StatusCode}
		_ = json.NewDecoder(resp.Body).Decode(&e.body)
		return e
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Run connects and serves commands until ctx is done, then waits for the
// running ones to stop.
func (a *Agent) Run(ctx context.Context) {
	defer a.wg.Wait()
	pause := a.cfg.Retry
	for ctx.Err() == nil {
		connected, err := a.serve(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			pause = a.cfg.Retry
		}
		wait := pause
		var se *statusError
		if errors.As(err, &se) && se.body.Code == protocol.ErrSuperseded {
			wait = 60 * a.cfg.Retry // probably a second agent: do not fight it
		}
		slog.Warn("link lost", "error", err, "retry", wait)
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		pause = min(2*pause, time.Minute)
	}
}

// serve runs one session until the first error.
func (a *Agent) serve(ctx context.Context) (bool, error) {
	swarmID, err := a.exec.SwarmID(ctx)
	if err != nil {
		return false, err
	}
	req := protocol.SessionRequest{SwarmID: swarmID}
	for _, e := range a.journal.pending() {
		req.Commands = append(req.Commands, e.ID)
	}
	var session protocol.SessionResponse
	if err := a.call(ctx, 10*time.Second, http.MethodPost, "/session", req, &session); err != nil {
		return false, err
	}
	a.mu.Lock()
	a.session = session.SessionID
	a.mu.Unlock()
	slog.Info("connected", "manager", a.cfg.ManagerURL)

	wait := time.Duration(session.PollWaitSeconds) * time.Second
	for {
		for _, e := range a.journal.pending() {
			if protocol.Final(e.Status.State) {
				a.report(ctx, e.ID)
			}
		}
		var cmds protocol.Commands
		path := "/commands?wait=" + wait.String()
		if err := a.call(ctx, wait+10*time.Second, http.MethodGet, path, nil, &cmds); err != nil {
			return true, err
		}
		for _, cmd := range cmds.Commands {
			a.handle(ctx, cmd)
		}
	}
}

func (a *Agent) handle(ctx context.Context, cmd protocol.Command) {
	if e, ok := a.journal.get(cmd.ID); ok { // delivered again
		a.report(ctx, e.ID)
		return
	}
	a.save(entry{ID: cmd.ID, Status: protocol.Status{State: protocol.Running}})
	a.report(ctx, cmd.ID)
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		run, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		var err error
		if cmd.Type == protocol.TypeDeployStack {
			err = a.exec.DeployStack(run, cmd.Deploy)
		} else {
			err = errors.New("unsupported")
		}
		if ctx.Err() != nil {
			return // shutting down: the command is delivered again after restart
		}
		st := protocol.Status{State: protocol.Succeeded}
		if err != nil {
			st = protocol.Status{State: protocol.Failed, Message: err.Error()}
		}
		a.save(entry{ID: cmd.ID, Status: st})
		a.report(ctx, cmd.ID) // on failure the poll loop tries again
	}()
}

func (a *Agent) save(e entry) {
	// the command still runs; only the memory of it is lost on restart
	if err := a.journal.put(e); err != nil {
		slog.Error("journal", "error", err)
	}
}

func (a *Agent) report(ctx context.Context, id string) {
	a.sending.Lock()
	defer a.sending.Unlock()
	e, ok := a.journal.get(id)
	if !ok {
		return
	}
	err := a.call(ctx, 10*time.Second, http.MethodPost, "/commands/"+id+"/status", e.Status, nil)
	var se *statusError
	gone := errors.As(err, &se) && se.code == http.StatusNotFound // the manager forgot it
	if err != nil && !gone {
		slog.Warn("status not delivered", "command", id, "error", err)
		return
	}
	// a running command stays pending: it has to be listed in the next session
	if protocol.Final(e.Status.State) {
		e.Reported = true
		a.save(e)
	}
}
