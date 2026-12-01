package tests

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

// TestExtractComponentsRollsBackOnSecondPhaseFailure makes the last save of the
// extraction fail and checks that the incident created for the moved components,
// its statuses and the association change are rolled back with it.
func TestExtractComponentsRollsBackOnSecondPhaseFailure(t *testing.T) {
	ctx := context.Background()
	d, g := newNotifDB(t)

	comp := &db.Component{
		Name: "extract probe " + uuid.NewString(),
		Attrs: []db.ComponentAttr{
			{Name: "region", Value: "EU-DE"},
			{Name: "category", Value: "Compute"},
			{Name: "type", Value: "ecs"},
		},
	}
	_, err := d.SaveComponent(ctx, comp)
	require.NoError(t, err)

	start := time.Now().UTC()
	impact := 2
	oldText := "source incident " + uuid.NewString()

	oldID, err := d.SaveIncident(ctx, &db.Incident{
		Text:       &oldText,
		StartDate:  &start,
		Impact:     &impact,
		Status:     event.OutDatedSystem,
		Type:       event.TypeIncident,
		Components: []db.Component{*comp},
	})
	require.NoError(t, err)

	incOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.Len(t, incOld.Components, 1)

	// An empty stored text fails saveIncidentFull after the new incident, its
	// statuses and the association removal were written. Updating the row rather
	// than the caller's copy also proves the extraction re-reads it in the
	// transaction.
	_, err = g.Exec("UPDATE incident SET text = '' WHERE id = $1", oldID)
	require.NoError(t, err)

	newText := "extracted incident " + uuid.NewString()
	description := "extract transaction probe"
	statusesBefore := tableCount(t, g, "incident_status", "TRUE")

	_, err = d.ExtractComponentsToNewIncident(
		ctx, []db.Component{*comp}, incOld, impact, newText, &description,
	)
	require.ErrorIs(t, err, db.ErrIncidentTextRequired)

	assert.Equal(t, int64(0), tableCount(t, g, "incident", "text = $1", newText))
	assert.Equal(t, statusesBefore, tableCount(t, g, "incident_status", "TRUE"))
	assert.Equal(t, int64(1), tableCount(t, g, "incident_component_relation",
		"incident_id = $1 AND component_id = $2", oldID, comp.ID))
}

// TestExtractComponentsUsesFreshIncidentState changes the source incident after
// the caller has read it and checks that the extraction works from the stored
// row: a component and a version written by the concurrent change must survive.
func TestExtractComponentsUsesFreshIncidentState(t *testing.T) {
	ctx := context.Background()
	d, _ := newNotifDB(t)

	probes := make([]*db.Component, 3)
	for i := range probes {
		probes[i] = newProbeComponent("extract probe "+uuid.NewString(), "EU-DE")
		_, err := d.SaveComponent(ctx, probes[i])
		require.NoError(t, err)
	}
	compA, compB, compC := probes[0], probes[1], probes[2]

	start := time.Now().UTC()
	impact := 2
	oldText := "source incident " + uuid.NewString()

	oldID, err := d.SaveIncident(ctx, &db.Incident{
		Text:       &oldText,
		StartDate:  &start,
		Impact:     &impact,
		Status:     event.OutDatedSystem,
		Type:       event.TypeIncident,
		Components: []db.Component{*compA, *compB},
	})
	require.NoError(t, err)

	staleOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.Len(t, staleOld.Components, 2)

	// The caller's copy is stale from here on: a concurrent writer adds a
	// component and bumps the version before the extraction starts.
	freshOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	added := db.IncidentStatus{
		IncidentID: oldID,
		Status:     event.IncidentDetected,
		Text:       "concurrent update",
		Timestamp:  time.Now().UTC(),
	}
	require.NoError(t, d.AddComponentToIncident(ctx, freshOld, compC, added))

	newText := "extracted incident " + uuid.NewString()
	description := "fresh read probe"
	inc, err := d.ExtractComponentsToNewIncident(
		ctx, []db.Component{*compA}, staleOld, impact, newText, &description,
	)
	require.NoError(t, err)
	require.Len(t, inc.Components, 1)
	assert.Equal(t, compA.ID, inc.Components[0].ID)

	after, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint{compB.ID, compC.ID}, incidentComponentIDs(after))
	assert.Equal(t, *freshOld.Version, *after.Version,
		"the extraction must keep the version written by the concurrent change")
}

// TestExtractComponentsAbortsOnSoftDeletedComponent soft-deletes a component
// between the caller's read and the extraction; the re-read must treat it as
// missing instead of extracting it with stale attributes.
func TestExtractComponentsAbortsOnSoftDeletedComponent(t *testing.T) {
	ctx := context.Background()
	d, g := newNotifDB(t)

	comp := newProbeComponent("extract probe "+uuid.NewString(), "EU-FR")
	_, err := d.SaveComponent(ctx, comp)
	require.NoError(t, err)

	start := time.Now().UTC()
	impact := 2
	oldText := "source incident " + uuid.NewString()
	oldID, err := d.SaveIncident(ctx, &db.Incident{
		Text:       &oldText,
		StartDate:  &start,
		Impact:     &impact,
		Status:     event.OutDatedSystem,
		Type:       event.TypeIncident,
		Components: []db.Component{*comp},
	})
	require.NoError(t, err)

	incOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)

	_, err = g.Exec("UPDATE component SET deleted_at = now() WHERE id = $1", comp.ID)
	require.NoError(t, err)

	newText := "extracted incident " + uuid.NewString()
	description := "soft delete probe"
	_, err = d.ExtractComponentsToNewIncident(
		ctx, []db.Component{*comp}, incOld, impact, newText, &description,
	)
	require.ErrorIs(t, err, db.ErrDBComponentDSNotExist)

	assert.Equal(t, int64(0), tableCount(t, g, "incident", "text = $1", newText))
	assert.Equal(t, int64(1), tableCount(t, g, "incident_component_relation",
		"incident_id = $1 AND component_id = $2", oldID, comp.ID))
}

// TestExtractComponentsKeepsOpenIncidentInterval extracts a component from an
// open incident and checks that the new incident keeps the source interval: the
// downtime between the original start and the extraction must not be dropped.
func TestExtractComponentsKeepsOpenIncidentInterval(t *testing.T) {
	ctx := context.Background()
	d, _ := newNotifDB(t)

	compA := newProbeComponent("extract probe "+uuid.NewString(), "EU-DE")
	compB := newProbeComponent("extract probe "+uuid.NewString(), "EU-DE")
	for _, c := range []*db.Component{compA, compB} {
		_, err := d.SaveComponent(ctx, c)
		require.NoError(t, err)
	}

	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Microsecond)
	impact := 2
	oldText := "source incident " + uuid.NewString()

	oldID, err := d.SaveIncident(ctx, &db.Incident{
		Text:       &oldText,
		StartDate:  &start,
		Impact:     &impact,
		Status:     event.OutDatedSystem,
		Type:       event.TypeIncident,
		Components: []db.Component{*compA, *compB},
	})
	require.NoError(t, err)

	incOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.Len(t, incOld.Components, 2)

	extractedAt := time.Now().UTC()
	newText := "extracted incident " + uuid.NewString()
	description := "open interval probe"
	inc, err := d.ExtractComponentsToNewIncident(
		ctx, []db.Component{*compA}, incOld, impact, newText, &description,
	)
	require.NoError(t, err)
	require.NotNil(t, inc.StartDate)
	assert.Equal(t, start, inc.StartDate.Truncate(time.Microsecond),
		"the extracted incident must inherit the source start")
	assert.Nil(t, inc.EndDate,
		"extraction from an open incident must leave the extracted incident open")

	newStored, err := d.GetIncident(ctx, int(inc.ID))
	require.NoError(t, err)
	require.NotNil(t, newStored.StartDate)
	assert.Equal(t, start, newStored.StartDate.Truncate(time.Microsecond))
	assert.Nil(t, newStored.EndDate)
	assert.ElementsMatch(t, []uint{compA.ID}, incidentComponentIDs(newStored))

	oldStored, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.NotNil(t, oldStored.StartDate)
	assert.Equal(t, start, oldStored.StartDate.Truncate(time.Microsecond))
	assert.ElementsMatch(t, []uint{compB.ID}, incidentComponentIDs(oldStored),
		"the extracted component must be removed from the source incident")

	movedFrom := incidentStatusWithText(t, newStored, "moved from")
	assert.WithinDuration(t, extractedAt, movedFrom.Timestamp, time.Minute,
		"the moved from status must stay at the extraction time")
	assert.NotEqual(t, start, movedFrom.Timestamp.UTC().Truncate(time.Microsecond))

	movedTo := incidentStatusWithText(t, oldStored, "moved to")
	assert.WithinDuration(t, extractedAt, movedTo.Timestamp, time.Minute,
		"the moved to status must stay at the extraction time")
	assert.NotEqual(t, start, movedTo.Timestamp.UTC().Truncate(time.Microsecond))
}

// TestExtractComponentsKeepsClosedIncidentInterval extracts from a closed
// incident and checks that the new incident covers the same closed interval, so
// the moved components keep the recorded downtime.
func TestExtractComponentsKeepsClosedIncidentInterval(t *testing.T) {
	ctx := context.Background()
	d, _ := newNotifDB(t)

	compA := newProbeComponent("extract probe "+uuid.NewString(), "EU-FR")
	compB := newProbeComponent("extract probe "+uuid.NewString(), "EU-FR")
	for _, c := range []*db.Component{compA, compB} {
		_, err := d.SaveComponent(ctx, c)
		require.NoError(t, err)
	}

	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	end := start.Add(45 * time.Minute)
	impact := 2
	oldText := "source incident " + uuid.NewString()

	oldID, err := d.SaveIncident(ctx, &db.Incident{
		Text:       &oldText,
		StartDate:  &start,
		EndDate:    &end,
		Impact:     &impact,
		Status:     event.OutDatedSystem,
		Type:       event.TypeIncident,
		Components: []db.Component{*compA, *compB},
	})
	require.NoError(t, err)

	incOld, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.NotNil(t, incOld.EndDate)

	extractedAt := time.Now().UTC()
	newText := "extracted incident " + uuid.NewString()
	description := "closed interval probe"
	inc, err := d.ExtractComponentsToNewIncident(
		ctx, []db.Component{*compA}, incOld, impact, newText, &description,
	)
	require.NoError(t, err)
	require.NotNil(t, inc.StartDate)
	require.NotNil(t, inc.EndDate)
	assert.Equal(t, start, inc.StartDate.Truncate(time.Microsecond),
		"the extracted incident must inherit the source start")
	assert.Equal(t, end, inc.EndDate.Truncate(time.Microsecond),
		"the extracted incident must inherit the source end")
	assert.Equal(t, event.OutDatedSystem, inc.Status,
		"closed extraction keeps the stored SYSTEM status; the API normalizes it")

	newStored, err := d.GetIncident(ctx, int(inc.ID))
	require.NoError(t, err)
	require.NotNil(t, newStored.StartDate)
	require.NotNil(t, newStored.EndDate)
	assert.Equal(t, start, newStored.StartDate.Truncate(time.Microsecond))
	assert.Equal(t, end, newStored.EndDate.Truncate(time.Microsecond))
	assert.ElementsMatch(t, []uint{compA.ID}, incidentComponentIDs(newStored))

	oldStored, err := d.GetIncident(ctx, int(oldID))
	require.NoError(t, err)
	require.NotNil(t, oldStored.EndDate)
	assert.Equal(t, end, oldStored.EndDate.Truncate(time.Microsecond),
		"the source incident must keep its end date")
	assert.ElementsMatch(t, []uint{compB.ID}, incidentComponentIDs(oldStored),
		"the extracted component must be removed from the source incident")

	movedFrom := incidentStatusWithText(t, newStored, "moved from")
	assert.WithinDuration(t, extractedAt, movedFrom.Timestamp, time.Minute,
		"the moved from status must stay at the extraction time")
	assert.NotEqual(t, start, movedFrom.Timestamp.UTC().Truncate(time.Microsecond))

	movedTo := incidentStatusWithText(t, oldStored, "moved to")
	assert.WithinDuration(t, extractedAt, movedTo.Timestamp, time.Minute,
		"the moved to status must stay at the extraction time")
	assert.NotEqual(t, start, movedTo.Timestamp.UTC().Truncate(time.Microsecond))
}

func incidentStatusWithText(t *testing.T, inc *db.Incident, substr string) db.IncidentStatus {
	t.Helper()

	for _, status := range inc.Statuses {
		if strings.Contains(status.Text, substr) {
			return status
		}
	}
	t.Fatalf("no status containing %q on incident %d", substr, inc.ID)

	return db.IncidentStatus{}
}

func incidentComponentIDs(inc *db.Incident) []uint {
	ids := make([]uint, len(inc.Components))
	for i := range inc.Components {
		ids[i] = inc.Components[i].ID
	}
	return ids
}
