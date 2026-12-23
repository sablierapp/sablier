package sablier

import (
	"context"
	"net/netip"

	"github.com/sablierapp/sablier/pkg/provider"
)

//go:generate go tool -modfile=../../tools.mod mockgen -package providertest -source=provider.go -destination=../provider/providertest/mock_provider.go *

// InstanceEvent wraps an instance state change with the event type that triggered it.
type InstanceEvent struct {
	Type provider.InstanceEventType
	Info InstanceInfo
}

// InstanceEventStream is returned by InstanceEvents.
//
// Events carries typed instance lifecycle notifications. Streams are expected
// to survive transient failures by reconnecting internally (the Docker-API
// based providers redial with capped backoff, indefinitely) rather than dying
// on the first hiccup; consumers pair the stream with periodic reconciliation
// for anything missed while disconnected.
//
// Err carries a terminal error only when the provider concludes the stream
// cannot be recovered; most providers never emit one. After a terminal error
// both channels are closed. On context cancellation both channels are closed
// without an error.
type InstanceEventStream struct {
	Events <-chan InstanceEvent
	Err    <-chan error
}

type Provider interface {
	InstanceStart(ctx context.Context, name string) error
	InstanceStop(ctx context.Context, name string) error
	InstanceInspect(ctx context.Context, name string) (InstanceInfo, error)
	InstanceGroups(ctx context.Context) (map[string][]string, error)
	InstanceList(ctx context.Context, options provider.InstanceListOptions) ([]InstanceConfiguration, error)

	// InstanceDependencies returns the direct dependencies of name (the instances
	// it must wait for before starting), each with the condition it must reach.
	// Sablier core walks these hints transitively, detects cycles, and orders the
	// starts; providers only report one instance's immediate dependencies.
	// Providers that do not support dependencies return nil, nil.
	InstanceDependencies(ctx context.Context, name string) ([]InstanceDependency, error)

	InstanceEvents(ctx context.Context, opts provider.InstanceEventsOptions) InstanceEventStream
}

// InstanceNameResolver is implemented by providers that accept several names
// for one instance, such as an AWS ECS service ARN or a Proxmox LXC container
// ID. Sessions are stored under the name InstanceInspect reports, so Sablier
// resolves a requested name before looking up its session: every name of an
// instance then shares one session.
type InstanceNameResolver interface {
	// InstanceName returns the name InstanceInspect reports for name, or name
	// itself when it cannot resolve it.
	InstanceName(ctx context.Context, name string) string
}

// ReadinessInspector is implemented by providers whose instances can report
// ready before traffic reaches them, such as a Kubernetes workload whose pods
// are ready before its Services route to them. Like InstanceNameResolver, it is
// found by type assertion on the Provider.
type ReadinessInspector interface {
	// InstanceInspectReadiness is InstanceInspect, except that it reports the
	// instance ready only once it receives traffic. Sablier calls it where it
	// decides whether the requests waiting for an instance may proceed. Every
	// other caller uses InstanceInspect, which stays cheaper.
	InstanceInspectReadiness(ctx context.Context, name string) (InstanceInfo, error)
}

// GoneChecker is implemented by providers that can tell an instance that no
// longer exists, or is being removed, from one that failed for another reason.
// When a group member fails, Sablier asks it, and drops a member that is gone
// from its groups, as the instance's removed event would, instead of failing
// the group's requests. Like InstanceNameResolver, it is found by type
// assertion on the Provider.
type GoneChecker interface {
	// InstanceGone reports whether name no longer exists or is being removed.
	// An error means it could not tell.
	InstanceGone(ctx context.Context, name string) (bool, error)
}

// ActivityTarget is what an ActivitySource needs to watch a running instance's
// traffic on the local host.
type ActivityTarget struct {
	// CgroupPath is the instance's absolute cgroup v2 directory, as seen by
	// Sablier.
	CgroupPath string
	// Ports are the ports the instance exposes, the default for
	// sablier.activity.ports.
	Ports []Port
}

// ActivityHost is implemented by providers whose instances can be watched for
// activity on the host Sablier runs on. Like InstanceNameResolver, it is found
// by type assertion on the Provider.
type ActivityHost interface {
	// InstanceActivityTarget returns the cgroup v2 path and exposed ports of a
	// running instance.
	InstanceActivityTarget(ctx context.Context, name string) (ActivityTarget, error)
	// ActivityIgnoredSources returns the current IPs of every container
	// labeled sablier.activity.ignore-source=true, managed by Sablier or not.
	ActivityIgnoredSources(ctx context.Context) ([]netip.Addr, error)
}
