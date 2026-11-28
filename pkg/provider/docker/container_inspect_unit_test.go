package docker

// Daemon-free tests for InstanceInspect; container_inspect_test.go covers the
// states against a real daemon.

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
	"github.com/sablierapp/sablier/pkg/sablier"
	"gotest.tools/v3/assert"
)

// stubInspectClient reports every container as running without a healthcheck,
// using the container name as its ID.
type stubInspectClient struct {
	client.APIClient
}

func (s *stubInspectClient) ContainerInspect(_ context.Context, name string, _ client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{Container: container.InspectResponse{
		ID:     name,
		State:  &container.State{Status: container.StateRunning},
		Config: &container.Config{},
	}}, nil
}

// TestInstanceInspect_NoHealthcheckWarnsOnce checks that the missing
// healthcheck warning is logged once per container, not on every inspect.
func TestInstanceInspect_NoHealthcheckWarnsOnce(t *testing.T) {
	var logs bytes.Buffer
	p := &Provider{Client: &stubInspectClient{}, l: slog.New(slog.NewTextHandler(&logs, nil))}

	for _, name := range []string{"first", "first", "second", "first", "second"} {
		info, err := p.InstanceInspect(t.Context(), name)
		assert.NilError(t, err)
		assert.Equal(t, info.Status, sablier.InstanceStatusReady)
	}

	warnings := strings.Count(logs.String(), "container running without healthcheck")
	assert.Equal(t, warnings, 2, logs.String())
	assert.Assert(t, strings.Contains(logs.String(), "container=first"))
	assert.Assert(t, strings.Contains(logs.String(), "container=second"))
}
