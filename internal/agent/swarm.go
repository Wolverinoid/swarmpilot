package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/docker/cli/cli/compose/convert"
	"github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"

	"github.com/Wolverinoid/swarmpilot/internal/compose"
	"github.com/Wolverinoid/swarmpilot/internal/protocol"
)

// Swarm executes commands through the Docker API.
type Swarm struct{ API client.APIClient }

// SwarmID fails unless the daemon is a swarm manager.
func (s Swarm) SwarmID(ctx context.Context) (string, error) {
	info, err := s.API.Info(ctx, client.InfoOptions{})
	if err != nil {
		return "", err
	}
	if !info.Info.Swarm.ControlAvailable || info.Info.Swarm.Cluster == nil {
		return "", errors.New("this node is not a swarm manager")
	}
	return info.Info.Swarm.Cluster.ID, nil
}

// DeployStack creates or updates the stack and waits until it converges.
// Applying the same file again changes nothing.
func (s Swarm) DeployStack(ctx context.Context, d protocol.DeployStack) error {
	project, err := compose.Load([]byte(d.Compose), d.Env)
	if err != nil {
		return err
	}
	stack, err := compose.Convert(ctx, d.Stack, project, s.API)
	if err != nil {
		return err
	}
	stackFilter := make(client.Filters).Add("label", convert.LabelNamespace+"="+d.Stack)

	networks, err := s.API.NetworkList(ctx, client.NetworkListOptions{Filters: stackFilter})
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, n := range networks.Items {
		have[n.Name] = true
	}
	for name, opts := range stack.Networks {
		if have[name] {
			continue
		}
		if opts.Driver == "" {
			opts.Driver = "overlay"
		}
		if _, err := s.API.NetworkCreate(ctx, name, opts); err != nil {
			return fmt.Errorf("network %s: %w", name, err)
		}
	}

	list, err := s.API.ServiceList(ctx, client.ServiceListOptions{Filters: stackFilter})
	if err != nil {
		return err
	}
	existing := map[string]swarm.Service{}
	for _, svc := range list.Items {
		existing[svc.Spec.Name] = svc
	}
	namespace := convert.NewNamespace(d.Stack)
	ids := map[string]string{} // id -> name
	for short, spec := range stack.Services {
		name := namespace.Scope(short)
		old, ok := existing[name]
		if !ok {
			created, err := s.API.ServiceCreate(ctx, client.ServiceCreateOptions{Spec: spec, QueryRegistry: true})
			if err != nil {
				return fmt.Errorf("create %s: %w", name, err)
			}
			ids[created.ID] = name
			continue
		}
		opts := client.ServiceUpdateOptions{Version: old.Version}
		// as stack deploy: keep the resolved digest while the image is the same
		if spec.TaskTemplate.ContainerSpec.Image == old.Spec.Labels[convert.LabelImage] {
			spec.TaskTemplate.ContainerSpec.Image = old.Spec.TaskTemplate.ContainerSpec.Image
			spec.TaskTemplate.Placement.Platforms = platforms(old.Spec.TaskTemplate.Placement)
		} else {
			opts.QueryRegistry = true
		}
		spec.TaskTemplate.ForceUpdate = old.Spec.TaskTemplate.ForceUpdate
		opts.Spec = spec
		if _, err := s.API.ServiceUpdate(ctx, old.ID, opts); err != nil {
			return fmt.Errorf("update %s: %w", name, err)
		}
		ids[old.ID] = name
	}
	return s.wait(ctx, ids)
}

func platforms(p *swarm.Placement) []swarm.Platform {
	if p == nil {
		return nil
	}
	return p.Platforms
}

func (s Swarm) wait(ctx context.Context, ids map[string]string) error {
	for {
		pending := ""
		for id, name := range ids {
			done, err := s.converged(ctx, id)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if !done {
				pending = name
			}
		}
		if pending == "" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s did not converge: %w", pending, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// converged: the wanted number of tasks of the current template are running.
func (s Swarm) converged(ctx context.Context, id string) (bool, error) {
	res, err := s.API.ServiceInspect(ctx, id, client.ServiceInspectOptions{})
	if err != nil {
		return false, err
	}
	svc := res.Service
	if u := svc.UpdateStatus; u != nil {
		switch u.State {
		case swarm.UpdateStateUpdating, swarm.UpdateStateRollbackStarted:
			return false, nil
		case swarm.UpdateStatePaused, swarm.UpdateStateRollbackPaused, swarm.UpdateStateRollbackCompleted:
			return false, fmt.Errorf("update %s: %s", u.State, u.Message)
		}
	}
	tasks, err := s.API.TaskList(ctx, client.TaskListOptions{Filters: make(client.Filters).Add("service", id)})
	if err != nil {
		return false, err
	}
	want, err := template(svc.Spec.TaskTemplate)
	if err != nil {
		return false, err
	}
	running, wanted := 0, 0
	for _, t := range tasks.Items {
		if t.DesiredState != swarm.TaskStateRunning {
			continue
		}
		wanted++
		got, err := template(t.Spec)
		if err != nil {
			return false, err
		}
		if t.Status.State == swarm.TaskStateRunning && string(got) == string(want) {
			running++
		}
	}
	if m := svc.Spec.Mode.Replicated; m != nil && m.Replicas != nil {
		wanted = int(*m.Replicas)
	}
	return running == wanted, nil
}

// template drops what the engine does not copy from a service to its tasks.
func template(spec swarm.TaskSpec) ([]byte, error) {
	spec.RestartPolicy, spec.Runtime = nil, ""
	if c := spec.ContainerSpec; c != nil {
		clone := *c
		if d := clone.DNSConfig; d != nil && len(d.Nameservers)+len(d.Search)+len(d.Options) == 0 {
			clone.DNSConfig = nil
		}
		spec.ContainerSpec = &clone
	}
	return json.Marshal(spec)
}
