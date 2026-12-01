package tests

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

// TestIncreaseIncidentImpactVersionPredicate checks that the impact bump is
// rejected for a stale version and that its status row is written only when the
// update succeeds.
func TestIncreaseIncidentImpactVersionPredicate(t *testing.T) {
	ctx := context.Background()
	d, g := newNotifDB(t)

	text := "impact probe " + uuid.NewString()
	start := time.Now().UTC()
	impact := 1

	id, err := d.SaveIncident(ctx, &db.Incident{
		Text:      &text,
		StartDate: &start,
		Impact:    &impact,
		Status:    event.IncidentDetected,
		System:    true,
		Type:      event.TypeIncident,
	})
	require.NoError(t, err)

	stale, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	version := *stale.Version
	stale.Version = intPtr(version - 1)

	_, err = d.IncreaseIncidentImpact(ctx, stale, 3)
	require.ErrorIs(t, err, db.ErrVersionConflict)

	unchanged, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	assert.Equal(t, impact, *unchanged.Impact)
	assert.Equal(t, version, *unchanged.Version)
	assert.Equal(t, int64(0), tableCount(t, g, "incident_status",
		"incident_id = $1 AND text = $2", id, "impact changed from 1 to 3"))

	fresh, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	updated, err := d.IncreaseIncidentImpact(ctx, fresh, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, *updated.Impact)
	assert.Equal(t, version+1, *updated.Version)

	stored, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	assert.Equal(t, 3, *stored.Impact)
	assert.Equal(t, version+1, *stored.Version)
	assert.Equal(t, int64(1), tableCount(t, g, "incident_status",
		"incident_id = $1 AND text = $2", id, "impact changed from 1 to 3"))
}
