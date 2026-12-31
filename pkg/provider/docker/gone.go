package docker

import (
	"context"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// InstanceGone reports whether the container no longer exists or is being
// removed. A deployer that replaces a container stops it, then removes it; in
// between, it is still a member of its groups.
func (p *Provider) InstanceGone(ctx context.Context, name string) (bool, error) {
	spec, err := p.Client.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return spec.Container.State.Status == container.StateRemoving, nil
}
