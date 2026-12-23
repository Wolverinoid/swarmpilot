// Command manager is the SwarmPilot manager.
package main

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/Wolverinoid/swarmpilot/internal/app"
	"github.com/Wolverinoid/swarmpilot/internal/manager"
)

func main() {
	os.Exit(app.Main("manager", app.Env("SP_LISTEN", ":8080"), os.Args[1:], setup))
}

// setup reads the prototype config; SP_AGENT_TOKENS is "cluster=token,...".
func setup(_ context.Context, mux *http.ServeMux) (func(), error) {
	cfg := manager.Config{APIToken: os.Getenv("SP_API_TOKEN"), AgentTokens: map[string]string{}}
	for _, pair := range strings.Split(os.Getenv("SP_AGENT_TOKENS"), ",") {
		if id, token, ok := strings.Cut(pair, "="); ok {
			cfg.AgentTokens[id] = token
		}
	}
	s, err := manager.New(cfg)
	if err != nil {
		return nil, err
	}
	s.Register(mux)
	return func() {}, nil
}
