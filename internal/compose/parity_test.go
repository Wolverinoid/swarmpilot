//go:build stand

package compose

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/moby/moby/client"
)

// TestParity runs inside a swarm manager (see test/parity.sh). Both ways of
// creating services go through the same daemon, so stored specs are comparable.
func TestParity(t *testing.T) {
	ctx := context.Background()
	docker := func(stdin []byte, args ...string) {
		cmd := exec.Command("docker", args...)
		cmd.Env = append(os.Environ(), "MODE=prod", "FROM_ENV=x")
		if stdin != nil {
			f, err := os.CreateTemp(t.TempDir(), "in")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(stdin); err != nil {
				t.Fatal(err)
			}
			if _, err := f.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			cmd.Stdin = f
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
	}
	api, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile("testdata/stack.yml")
	if err != nil {
		t.Fatal(err)
	}
	specs := func() map[string]string {
		list, err := api.ServiceList(ctx, client.ServiceListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, s := range list.Items {
			b, err := json.Marshal(s.Spec)
			if err != nil {
				t.Fatal(err)
			}
			out[s.Spec.Name] = string(b)
		}
		return out
	}

	docker([]byte("v"), "secret", "create", "token", "-")
	docker([]byte("v"), "config", "create", "settings", "-")
	args := []string{"stack", "deploy", "--resolve-image", "never", "-c", "-"}
	// newer CLIs wait for the tasks to start unless told not to; 25 has no flag
	help, err := exec.Command("docker", "stack", "deploy", "--help").Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(help), "--detach") {
		args = append(args, "--detach=true")
	}
	docker(content, append(args, "demo")...)
	want := specs()
	for name := range want {
		docker(nil, "service", "rm", name) // networks stay, so their IDs match
	}

	p, err := Load(content, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := Convert(ctx, "demo", p, api)
	if err != nil {
		t.Fatal(err)
	}
	for _, spec := range stack.Services {
		if _, err := api.ServiceCreate(ctx, client.ServiceCreateOptions{Spec: spec}); err != nil {
			t.Fatal(err)
		}
	}
	got := specs()
	if len(want) != len(stack.Services) || len(got) != len(want) {
		t.Fatalf("services: stack deploy %d, ours %d", len(want), len(got))
	}
	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s differs\nstack deploy: %s\nours:         %s", name, want[name], got[name])
		}
	}
}
