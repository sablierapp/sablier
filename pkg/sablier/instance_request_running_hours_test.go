package sablier_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sablierapp/sablier/pkg/sablier"
	"go.uber.org/mock/gomock"
	"gotest.tools/v3/assert"
)

func TestInstanceRequest_ExtendsExpirationInsideRunningHours(t *testing.T) {
	manager, sessions, _ := setupSablier(t)
	ctx := t.Context()

	now := time.Now()
	start := now.Add(-time.Minute)
	end := now.Add(3 * time.Minute)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d", start.Hour(), start.Minute(), end.Hour(), end.Minute())

	state := sablier.InstanceInfo{
		Name:         "nginx",
		Status:       sablier.InstanceStatusReady,
		RunningHours: spec,
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(state, nil)
	sessions.EXPECT().Put(ctx, state, gomock.Any()).DoAndReturn(func(_ context.Context, _ sablier.InstanceInfo, ttl time.Duration) error {
		if ttl <= 10*time.Second {
			t.Fatalf("expected ttl to be extended during running-hours, got %s", ttl)
		}
		return nil
	})

	info, err := manager.InstanceRequest(ctx, "nginx", 10*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, info.Name, "nginx")
}

func TestInstanceRequest_DoesNotExtendExpirationOutsideRunningHours(t *testing.T) {
	manager, sessions, _ := setupSablier(t)
	ctx := t.Context()

	now := time.Now()
	start := now.Add(-4 * time.Hour)
	end := now.Add(-2 * time.Hour)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d", start.Hour(), start.Minute(), end.Hour(), end.Minute())

	state := sablier.InstanceInfo{
		Name:         "nginx",
		Status:       sablier.InstanceStatusReady,
		RunningHours: spec,
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(state, nil)
	sessions.EXPECT().Put(ctx, state, 20*time.Second).Return(nil)

	info, err := manager.InstanceRequest(ctx, "nginx", 20*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, info.Name, "nginx")
}

func TestInstanceRequest_DoesNotExtendExpirationOnExcludedDay(t *testing.T) {
	manager, sessions, _ := setupSablier(t)
	ctx := t.Context()

	now := time.Now()
	start := now.Add(-time.Minute)
	end := now.Add(3 * time.Minute)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d", start.Hour(), start.Minute(), end.Hour(), end.Minute())

	// Restrict the window to every weekday except today so the window is inactive.
	var days []string
	for d := time.Sunday; d <= time.Saturday; d++ {
		if d != start.Weekday() {
			days = append(days, d.String())
		}
	}

	state := sablier.InstanceInfo{
		Name:         "nginx",
		Status:       sablier.InstanceStatusReady,
		RunningHours: spec,
		RunningDays:  strings.Join(days, ","),
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(state, nil)
	sessions.EXPECT().Put(ctx, state, 20*time.Second).Return(nil)

	info, err := manager.InstanceRequest(ctx, "nginx", 20*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, info.Name, "nginx")
}

func TestInstanceRequest_ExtendsExpirationToTheLastWindowEnd(t *testing.T) {
	manager, sessions, _ := setupSablier(t)
	ctx := t.Context()

	// Two windows: one that ends soon and one that ends later. The session has
	// to be extended to the later end, not the first window's.
	now := time.Now()
	nearStart := now.Add(-time.Minute)
	nearEnd := now.Add(2 * time.Minute)
	farStart := now.Add(-time.Minute)
	farEnd := now.Add(5 * time.Minute)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d,%02d:%02d-%02d:%02d",
		nearStart.Hour(), nearStart.Minute(), nearEnd.Hour(), nearEnd.Minute(),
		farStart.Hour(), farStart.Minute(), farEnd.Hour(), farEnd.Minute())

	state := sablier.InstanceInfo{
		Name:         "nginx",
		Status:       sablier.InstanceStatusReady,
		RunningHours: spec,
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(state, nil)
	sessions.EXPECT().Put(ctx, state, gomock.Any()).DoAndReturn(func(_ context.Context, _ sablier.InstanceInfo, ttl time.Duration) error {
		// The later window ends at least ~4 minutes from now.
		if ttl <= 3*time.Minute {
			t.Fatalf("expected ttl to reach the last window end, got %s", ttl)
		}
		return nil
	})

	info, err := manager.InstanceRequest(ctx, "nginx", 10*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, info.Name, "nginx")
}

func TestInstanceRequest_MultipleWindowsOutsideAnyWindowDoesNotExtend(t *testing.T) {
	manager, sessions, _ := setupSablier(t)
	ctx := t.Context()

	now := time.Now()
	firstStart := now.Add(-4 * time.Hour)
	firstEnd := now.Add(-3 * time.Hour)
	secondStart := now.Add(-2 * time.Hour)
	secondEnd := now.Add(-time.Hour)
	spec := fmt.Sprintf("%02d:%02d-%02d:%02d,%02d:%02d-%02d:%02d",
		firstStart.Hour(), firstStart.Minute(), firstEnd.Hour(), firstEnd.Minute(),
		secondStart.Hour(), secondStart.Minute(), secondEnd.Hour(), secondEnd.Minute())

	state := sablier.InstanceInfo{
		Name:         "nginx",
		Status:       sablier.InstanceStatusReady,
		RunningHours: spec,
	}

	sessions.EXPECT().Get(ctx, "nginx").Return(state, nil)
	sessions.EXPECT().Put(ctx, state, 20*time.Second).Return(nil)

	info, err := manager.InstanceRequest(ctx, "nginx", 20*time.Second)
	assert.NilError(t, err)
	assert.Equal(t, info.Name, "nginx")
}
