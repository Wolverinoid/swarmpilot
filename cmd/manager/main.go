// Command manager is the SwarmPilot manager.
package main

import (
	"os"

	"github.com/Wolverinoid/swarmpilot/internal/app"
)

func main() {
	os.Exit(app.Main("manager", app.Env("SP_LISTEN", ":8080"), os.Args[1:]))
}
