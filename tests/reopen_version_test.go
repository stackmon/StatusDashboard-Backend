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

// TestReOpenIncidentVersionPredicate checks that reopening an incident clears
// end_date only when the supplied version still matches the stored one.
func TestReOpenIncidentVersionPredicate(t *testing.T) {
	ctx := context.Background()
	d, _ := newNotifDB(t)

	text := "reopen probe " + uuid.NewString()
	start := time.Now().UTC()
	end := start.Add(time.Hour)
	impact := 2

	id, err := d.SaveIncident(ctx, &db.Incident{
		Text:      &text,
		StartDate: &start,
		EndDate:   &end,
		Impact:    &impact,
		Status:    event.IncidentResolved,
		Type:      event.TypeIncident,
	})
	require.NoError(t, err)

	stale, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	version := *stale.Version
	stale.Version = intPtr(version - 1)

	require.ErrorIs(t, d.ReOpenIncident(ctx, stale), db.ErrVersionConflict)

	unchanged, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	require.NotNil(t, unchanged.EndDate, "a conflicting reopen must not clear end_date")
	assert.Equal(t, version, *unchanged.Version)

	fresh, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	require.NoError(t, d.ReOpenIncident(ctx, fresh))

	reopened, err := d.GetIncident(ctx, int(id))
	require.NoError(t, err)
	assert.Nil(t, reopened.EndDate)
	assert.Equal(t, version+1, *reopened.Version)
	assert.Equal(t, version+1, *fresh.Version)
}
