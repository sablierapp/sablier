package sablier

import (
	"context"
	"errors"
	"testing"

	"github.com/neilotoole/slogt"
	"gotest.tools/v3/assert"
)

// listingProvider lists groups with listing and says the instances in gone
// are gone, calling onCheck first.
type listingProvider struct {
	*fakeAAProvider
	listing func() map[string][]string
	gone    map[string]bool
	onCheck func()
}

func (p *listingProvider) InstanceGroups(context.Context) (map[string][]string, error) {
	return p.listing(), nil
}

func (p *listingProvider) InstanceGone(_ context.Context, name string) (bool, error) {
	if p.onCheck != nil {
		p.onCheck()
	}
	return p.gone[name], nil
}

func setupListing(t *testing.T) (*Sablier, *listingProvider) {
	p := &listingProvider{fakeAAProvider: &fakeAAProvider{}, gone: map[string]bool{"old": true}}
	s := New(slogt.New(t), newFakeAAStore(), p)
	s.SetGroups(map[string][]string{"web": {"old", "new"}})
	return s, p
}

// A member found gone while a reconciliation lists is not put back by the
// listing, which is older.
func TestReconciliation_KeepsOutMemberFoundGoneWhileListing(t *testing.T) {
	s, p := setupListing(t)
	p.listing = func() map[string][]string {
		dropped, _ := s.dropIfGone(t.Context(), "old", "web", errors.New("No such container: old"))
		assert.Assert(t, dropped)
		return map[string][]string{"web": {"old", "new"}}
	}
	s.reconcileGroups(t.Context(), "reconciliation")
	assert.DeepEqual(t, s.Groups()["web"], []string{"new"})
}

// A listing that begins after a gone check began may hold a container that
// replaced the gone one under its name: the check leaves it in place.
func TestReconciliation_KeepsReplacementListedWhileChecking(t *testing.T) {
	s, p := setupListing(t)
	p.listing = func() map[string][]string { return map[string][]string{"web": {"old", "new"}} }
	p.onCheck = func() { s.reconcileGroups(t.Context(), "reconciliation") }
	dropped, _ := s.dropIfGone(t.Context(), "old", "web", errors.New("No such container: old"))
	assert.Assert(t, !dropped)
	assert.DeepEqual(t, s.Groups()["web"], []string{"old", "new"})
}
