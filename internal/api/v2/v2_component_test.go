package v2

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/stackmon/otc-status-dashboard/internal/db"
)

func TestToAPIComponentAlwaysEmitsAttributes(t *testing.T) {
	t.Parallel()

	comp := toAPIComponent(db.Component{ID: 164, Name: "Cloud Container Service"})

	require.NotNil(t, comp.Attributes)
	assert.Empty(t, comp.Attributes)

	payload, err := json.Marshal(comp)
	require.NoError(t, err)
	assert.JSONEq(t,
		`{"id":164,"name":"Cloud Container Service","attributes":[]}`,
		string(payload),
	)
}

func TestToAPIComponentMapsAttributes(t *testing.T) {
	t.Parallel()

	comp := toAPIComponent(db.Component{
		ID:   287,
		Name: "Cloud Container Engine",
		Attrs: []db.ComponentAttr{
			{Name: "category", Value: "Container"},
			{Name: "region", Value: "EU-DE"},
			{Name: "type", Value: "cce"},
		},
	})

	assert.Equal(t, 287, comp.ID)
	assert.Equal(t, "Cloud Container Engine", comp.Name)
	assert.ElementsMatch(t, []ComponentAttribute{
		{Name: "category", Value: "Container"},
		{Name: "region", Value: "EU-DE"},
		{Name: "type", Value: "cce"},
	}, comp.Attributes)
}

type stubIncidentStore struct {
	components []db.Component
	getErr     error
	moveErr    error
	closeOld   bool
	moves      int
}

func (s *stubIncidentStore) GetIncidentComponents(context.Context, int) ([]db.Component, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.components, nil
}

func (s *stubIncidentStore) MoveComponentFromOldToAnotherIncident(
	_ context.Context, _ *db.Component, _, incNew *db.Incident, closeOld bool,
) (*db.Incident, error) {
	s.moves++
	s.closeOld = closeOld
	if s.moveErr != nil {
		return nil, s.moveErr
	}
	return incNew, nil
}

// The close decision must come from the component list re-read before the move,
// not from the opened-incident snapshot this request started with.
func TestMoveComponentIfFoundReloadsComponents(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		snapshot  []db.Component
		fresh     []db.Component
		wantClose bool
	}{
		{
			name:      "stale single component now has a peer",
			snapshot:  []db.Component{{ID: 7}},
			fresh:     []db.Component{{ID: 7}, {ID: 8}},
			wantClose: false,
		},
		{
			name:      "component is the last one",
			snapshot:  []db.Component{{ID: 7}, {ID: 8}},
			fresh:     []db.Component{{ID: 7}},
			wantClose: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			store := &stubIncidentStore{components: tc.fresh}
			inc := &db.Incident{ID: 10, Components: tc.snapshot}
			result := &ProcessComponentResp{ComponentID: 7}

			moved, err := moveComponentIfFound(
				context.Background(), store, zap.NewNop(), &db.Component{ID: 7}, inc, &db.Incident{ID: 20}, result,
			)
			require.NoError(t, err)
			assert.True(t, moved)
			require.Equal(t, 1, store.moves)
			assert.Equal(t, tc.wantClose, store.closeOld)
			assert.Equal(t, 20, result.IncidentID)
		})
	}
}

func TestMoveComponentIfFoundSkipsUnknownComponent(t *testing.T) {
	t.Parallel()

	store := &stubIncidentStore{components: []db.Component{{ID: 7}}}
	inc := &db.Incident{ID: 10, Components: []db.Component{{ID: 7}}}

	moved, err := moveComponentIfFound(
		context.Background(), store, zap.NewNop(), &db.Component{ID: 8}, inc, &db.Incident{ID: 20},
		&ProcessComponentResp{ComponentID: 8},
	)
	require.NoError(t, err)
	assert.False(t, moved)
	assert.Zero(t, store.moves)
}

func TestMoveComponentIfFoundStopsOnReloadError(t *testing.T) {
	t.Parallel()

	reloadErr := errors.New("reload failed")
	store := &stubIncidentStore{getErr: reloadErr}
	inc := &db.Incident{ID: 10, Components: []db.Component{{ID: 7}}}

	moved, err := moveComponentIfFound(
		context.Background(), store, zap.NewNop(), &db.Component{ID: 7}, inc, &db.Incident{ID: 20},
		&ProcessComponentResp{ComponentID: 7},
	)
	require.ErrorIs(t, err, reloadErr)
	assert.False(t, moved)
	assert.Zero(t, store.moves)
}
