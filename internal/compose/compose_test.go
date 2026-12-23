package compose

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

var update = flag.Bool("update", false, "rewrite golden files")

var testEnv = map[string]string{"MODE": "prod", "FROM_ENV": "x"}

type fakeAPI struct{ client.APIClient }

func (fakeAPI) SecretList(context.Context, client.SecretListOptions) (client.SecretListResult, error) {
	s := swarm.Secret{ID: "secret-id"}
	s.Spec.Name = "token"
	return client.SecretListResult{Items: []swarm.Secret{s}}, nil
}

func (fakeAPI) ConfigList(context.Context, client.ConfigListOptions) (client.ConfigListResult, error) {
	c := swarm.Config{ID: "config-id"}
	c.Spec.Name = "settings"
	return client.ConfigListResult{Items: []swarm.Config{c}}, nil
}

func TestGolden(t *testing.T) {
	content, err := os.ReadFile("testdata/stack.yml")
	if err != nil {
		t.Fatal(err)
	}
	p, err := Load(content, testEnv)
	if err != nil {
		t.Fatal(err)
	}
	stack, err := Convert(context.Background(), "demo", p, fakeAPI{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.MarshalIndent(stack, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	const golden = "testdata/stack.golden.json"
	if *update {
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("differs from %s, run go test -update and review the diff:\n%s", golden, got)
	}
	labels := stack.Services["rag-worker"].Labels
	if labels["swarmctl.metric.query"] != `redis_queue_length{queue="rag"}` || labels["swarmctl.max_replicas"] != "20" {
		t.Fatalf("deploy.labels: %v", labels)
	}
}

func TestLoadRejects(t *testing.T) {
	const svc = "version: \"3.8\"\nservices:\n  a:\n    image: nginx\n"
	for name, c := range map[string]struct{ yml, want string }{
		"env_file":      {svc + "    env_file: /etc/passwd\n", "env_file"},
		"secret file":   {svc + "secrets:\n  s:\n    file: /etc/passwd\n", "secrets.s"},
		"config file":   {svc + "configs:\n  c:\n    file: /etc/passwd\n", "configs.c"},
		"relative bind": {svc + "    volumes: [\"./x:/x\"]\n", "absolute"},
		"home bind":     {svc + "    volumes: [\"~/x:/x\"]\n", "absolute"},
		"no image":      {"version: \"3.8\"\nservices:\n  a: {}\n", "image"},
		"forbidden":     {svc + "    extends: {service: b}\n", "extends"},
	} {
		_, err := Load([]byte(c.yml), nil)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", name, err, c.want)
		}
	}
}

func TestLoadIgnoresProcessEnv(t *testing.T) {
	t.Setenv("LEAK", "secret")
	p, err := Load([]byte("version: \"3.8\"\nservices:\n  a:\n    image: nginx\n    environment: [\"V=${LEAK}\"]\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if v := p.Config.Services[0].Environment["V"]; v == nil || *v != "" {
		t.Fatalf("V = %v", v)
	}
}
