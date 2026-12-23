// Package compose turns a compose file into Swarm specs the way
// "docker stack deploy" does, using the docker/cli packages.
package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/cli/cli/compose/convert"
	"github.com/docker/cli/cli/compose/loader"
	"github.com/docker/cli/cli/compose/schema"
	"github.com/docker/cli/cli/compose/types"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// MinEngineVersion is the oldest Docker Engine the parity check passes on.
const MinEngineVersion = "25.0"

// Project is a loaded compose file.
type Project struct {
	Config *types.Config
	// Warnings lists properties that stack deploy ignores.
	Warnings []string
}

// Stack is what has to be created in the swarm.
type Stack struct {
	Networks         map[string]client.NetworkCreateOptions `json:"networks"`
	ExternalNetworks []string                               `json:"externalNetworks"`
	Services         map[string]swarm.ServiceSpec           `json:"services"`
}

// Load parses and validates a compose file. Variables come only from env, never
// from the process environment. The file comes over the API, so everything that
// would read the filesystem of the loading process is rejected.
func Load(content []byte, env map[string]string) (*Project, error) {
	dict, err := loader.ParseYAML(content)
	if err != nil {
		return nil, err
	}
	if err := checkHostFiles(dict); err != nil {
		return nil, err
	}
	if env == nil {
		env = map[string]string{}
	}
	config, err := loader.Load(types.ConfigDetails{
		Version:     schema.Version(dict),
		WorkingDir:  "/",
		ConfigFiles: []types.ConfigFile{{Filename: "compose.yml", Config: dict}},
		Environment: env,
	})
	var forbidden *loader.ForbiddenPropertiesError
	if errors.As(err, &forbidden) {
		return nil, fmt.Errorf("unsupported options %v: %w", slices.Sorted(maps.Keys(forbidden.Properties)), err)
	}
	if err != nil {
		return nil, err
	}
	for _, svc := range config.Services {
		if _, err := reference.ParseAnyReference(svc.Image); err != nil {
			return nil, fmt.Errorf("invalid image reference for service %s: %w", svc.Name, err)
		}
		// checked after interpolation: a relative path would silently point into "/"
		for _, v := range svc.Volumes {
			if v.Type == "bind" && !strings.HasPrefix(v.Source, "/") {
				return nil, fmt.Errorf("service %s: bind source %q must be an absolute path", svc.Name, v.Source)
			}
		}
	}

	p := &Project{Config: config}
	p.Warnings = append(p.Warnings, loader.GetUnsupportedProperties(dict)...)
	for name := range loader.GetDeprecatedProperties(dict) {
		p.Warnings = append(p.Warnings, name)
	}
	slices.Sort(p.Warnings)
	return p, nil
}

func checkHostFiles(dict map[string]any) error {
	services, _ := dict["services"].(map[string]any)
	for name, raw := range services {
		svc, _ := raw.(map[string]any)
		if _, ok := svc["env_file"]; ok {
			return fmt.Errorf("service %s: env_file is not supported, pass variables in env", name)
		}
		volumes, _ := svc["volumes"].([]any)
		for _, v := range volumes {
			// relative and "~" sources would be expanded with our own paths
			var source string
			switch v := v.(type) {
			case string:
				source = v
			case map[string]any:
				source, _ = v["source"].(string)
			}
			if strings.HasPrefix(source, ".") || strings.HasPrefix(source, "~") {
				return fmt.Errorf("service %s: bind source %q must be an absolute path", name, source)
			}
		}
	}
	for _, section := range []string{"secrets", "configs"} {
		objects, _ := dict[section].(map[string]any)
		for name, raw := range objects {
			obj, _ := raw.(map[string]any)
			if _, ok := obj["file"]; ok {
				return fmt.Errorf("%s.%s: file is not supported, use an external object", section, name)
			}
		}
	}
	return nil
}

// Convert builds the specs of the stack. The client is used to resolve IDs of
// external secrets and configs.
func Convert(ctx context.Context, stack string, p *Project, api client.APIClient) (*Stack, error) {
	namespace := convert.NewNamespace(stack)
	used := map[string]struct{}{}
	for _, svc := range p.Config.Services {
		if len(svc.Networks) == 0 {
			used["default"] = struct{}{}
		}
		for name := range svc.Networks {
			used[name] = struct{}{}
		}
	}
	networks, external := convert.Networks(namespace, p.Config.Networks, used)
	services, err := convert.Services(ctx, namespace, p.Config, api)
	if err != nil {
		return nil, err
	}
	slices.Sort(external)
	return &Stack{Networks: networks, ExternalNetworks: external, Services: services}, nil
}
