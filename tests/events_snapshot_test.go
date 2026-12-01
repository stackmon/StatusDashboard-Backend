package tests

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/conf"
	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

// Info events and their history are read in two statements. The returned
// statuses must be attached to the incidents they belong to, never to a
// neighbour that happens to be in the same result set.
func TestInfoEventsIncludeOwnStatuses(t *testing.T) {
	truncateIncidents(t)
	sqlDB := openRawDB(t)

	firstID := insertInfoIncident(t, sqlDB, "first info event")
	secondID := insertInfoIncident(t, sqlDB, "second info event")

	insertIncidentStatus(t, sqlDB, firstID, string(event.InfoPlanned), "first planned")
	insertIncidentStatus(t, sqlDB, secondID, string(event.InfoPlanned), "second planned")
	insertIncidentStatus(t, sqlDB, secondID, string(event.InfoActive), "second active")

	d, err := db.New(&conf.Config{DB: databaseURL})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	events, err := d.GetInfoEvents(context.Background())
	require.NoError(t, err)
	require.Len(t, events, 2)

	statuses := make(map[uint][]db.IncidentStatus, len(events))
	for _, inc := range events {
		require.NotEmpty(t, inc.Statuses, "every incident carries its history")
		for _, status := range inc.Statuses {
			assert.Equal(t, inc.ID, status.IncidentID, "status belongs to another incident")
		}
		statuses[inc.ID] = inc.Statuses
	}

	require.Len(t, statuses[firstID], 1)
	assert.Equal(t, "first planned", statuses[firstID][0].Text)
	require.Len(t, statuses[secondID], 2)
	assert.Equal(t, "second planned", statuses[secondID][0].Text)
	assert.Equal(t, "second active", statuses[secondID][1].Text)
}

func insertInfoIncident(t *testing.T, sqlDB *sql.DB, text string) uint {
	t.Helper()

	var id uint
	require.NoError(t, sqlDB.QueryRow(
		"INSERT INTO incident (text, start_date, impact, system, type, status) "+
			"VALUES ($1, now(), 0, false, $2, $3) RETURNING id",
		text, event.TypeInformation, event.InfoPlanned).Scan(&id))
	return id
}
