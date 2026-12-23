// Package protocol holds the agent API types and versions.
package protocol

// Prefix carries the major protocol version.
const Prefix = "/agent/v1"

// SessionHeader identifies the agent session on every request but the first.
const SessionHeader = "X-SP-Session"

// Command states.
const (
	Queued    = "queued"
	Delivered = "delivered"
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Expired   = "expired"
	Unknown   = "unknown"
)

// Error codes of 409 responses.
const (
	ErrSuperseded = "session_superseded"
	ErrNoSession  = "session_unknown"
	ErrWrongSwarm = "swarm_mismatch"
)

// TypeDeployStack is the only command of the prototype.
const TypeDeployStack = "deploy_stack"

// Final reports whether the state never changes again.
func Final(state string) bool {
	return state == Succeeded || state == Failed || state == Expired
}

// SessionRequest greets the manager. Commands lists what the agent is running
// or has not reported yet; everything else it was given is delivered again.
type SessionRequest struct {
	SwarmID  string   `json:"swarmId"`
	Commands []string `json:"commands"`
}

// SessionResponse starts a session.
type SessionResponse struct {
	SessionID       string `json:"sessionId"`
	PollWaitSeconds int    `json:"pollWaitSeconds"`
}

// Command is a unit of work for the agent.
type Command struct {
	ID          string      `json:"id"`
	Type        string      `json:"type"`
	ResourceKey string      `json:"resourceKey"`
	TTLSeconds  int         `json:"ttlSeconds"`
	Deploy      DeployStack `json:"payload"`
}

// DeployStack is the payload of deploy_stack.
type DeployStack struct {
	Stack   string            `json:"stack"`
	Compose string            `json:"compose"`
	Env     map[string]string `json:"env,omitempty"`
}

// Commands answers a long poll.
type Commands struct {
	Commands []Command `json:"commands"`
}

// Status reports progress or the result of a command.
type Status struct {
	State   string `json:"state"`
	Message string `json:"message,omitempty"`
}

// Error is the body of a failed request.
type Error struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}
