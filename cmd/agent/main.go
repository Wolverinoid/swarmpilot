// Command agent is the SwarmPilot agent.
package main

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/moby/moby/client"

	"github.com/Wolverinoid/swarmpilot/internal/agent"
	"github.com/Wolverinoid/swarmpilot/internal/app"
)

func main() {
	os.Exit(app.Main("agent", app.Env("SP_AGENT_LISTEN", ":8081"), os.Args[1:], setup))
}

func setup(ctx context.Context, _ *http.ServeMux) (func(), error) {
	token := os.Getenv("SP_AGENT_TOKEN")
	if path := os.Getenv("SP_AGENT_TOKEN_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		token = strings.TrimSpace(string(data))
	}
	api, err := client.New(client.FromEnv)
	if err != nil {
		return nil, err
	}
	a, err := agent.New(agent.Config{
		ManagerURL: os.Getenv("SP_AGENT_MANAGER_URL"),
		Token:      token,
		Journal:    app.Env("SP_AGENT_JOURNAL", "/var/lib/swarmpilot-agent/journal.json"),
	}, agent.Swarm{API: api})
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { a.Run(ctx); close(done) }()
	return func() { <-done }, nil
}
