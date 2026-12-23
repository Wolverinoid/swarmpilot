// Command agent is the SwarmPilot agent.
package main

import (
	"os"

	"github.com/Wolverinoid/swarmpilot/internal/app"
)

func main() {
	os.Exit(app.Main("agent", app.Env("SP_AGENT_LISTEN", ":8081"), os.Args[1:]))
}
