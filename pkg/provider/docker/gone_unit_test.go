package docker

// Daemon-free tests for InstanceGone.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/sablierapp/sablier/pkg/sablier"
	"gotest.tools/v3/assert"
)

var _ sablier.GoneChecker = (*Provider)(nil)

// stubGoneClient reports the container in state; "" means no such container,
// and inspectErr any other inspect failure.
type stubGoneClient struct {
	client.APIClient
	state      container.ContainerState
	inspectErr error
}

func (s *stubGoneClient) ContainerList(context.Context, client.ContainerListOptions) (client.ContainerListResult, error) {
	labels := map[string]string{sablier.LabelEnable: "true", sablier.LabelGroup: "web"}
	return client.ContainerListResult{Items: []container.Summary{
		{Names: []string{"/old"}, State: container.StateRemoving, Labels: labels},
		{Names: []string{"/new"}, State: container.StateRunning, Labels: labels},
	}}, nil
}

func (s *stubGoneClient) ContainerInspect(_ context.Context, name string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	if s.inspectErr != nil {
		return client.ContainerInspectResult{}, s.inspectErr
	}
	if s.state == "" {
		return client.ContainerInspectResult{}, fmt.Errorf("No such container: %s: %w", name, cerrdefs.ErrNotFound)
	}
	return client.ContainerInspectResult{Container: container.InspectResponse{
		ID:     name,
		State:  &container.State{Status: s.state},
		Config: &container.Config{},
	}}, nil
}

func TestInstanceGone(t *testing.T) {
	for _, tt := range []struct {
		state container.ContainerState
		gone  bool
	}{
		{"", true},
		{container.StateRemoving, true},
		{container.StateExited, false},
		{container.StateRunning, false},
		{container.StateDead, false},
	} {
		p := &Provider{Client: &stubGoneClient{state: tt.state}}
		gone, err := p.InstanceGone(t.Context(), "app")
		assert.NilError(t, err)
		assert.Equal(t, gone, tt.gone, "state %q", tt.state)
	}

	// An inspect that fails for another reason says nothing.
	p := &Provider{Client: &stubGoneClient{inspectErr: errors.New("daemon unreachable")}}
	gone, err := p.InstanceGone(t.Context(), "app")
	assert.ErrorContains(t, err, "daemon unreachable")
	assert.Assert(t, !gone)
}

// A container being removed is on its way out of its groups: listing them
// must not put it back.
func TestInstanceGroups_SkipsContainersBeingRemoved(t *testing.T) {
	p := &Provider{Client: &stubGoneClient{}, l: slog.New(slog.NewTextHandler(io.Discard, nil))}
	groups, err := p.InstanceGroups(t.Context())
	assert.NilError(t, err)
	assert.DeepEqual(t, groups, map[string][]string{"web": {"new"}})
}
