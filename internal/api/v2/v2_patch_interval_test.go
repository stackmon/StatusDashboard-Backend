package v2

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

func patchTimePtr(value time.Time) *time.Time {
	return &value
}

func TestCheckPatchDataClosedIncidentInterval(t *testing.T) {
	storedStart := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	storedEnd := storedStart.Add(4 * time.Hour)
	impact := 2

	tests := []struct {
		name        string
		startDate   *time.Time
		endDate     *time.Time
		expectedErr error
	}{
		{
			name:        "both dates edited into an inverted interval",
			startDate:   patchTimePtr(storedEnd.Add(-time.Hour)),
			endDate:     patchTimePtr(storedStart.Add(time.Hour)),
			expectedErr: errors.ErrIncidentPatchEndDateNotAfterStart,
		},
		{
			name:        "start edited after the stored end",
			startDate:   patchTimePtr(storedEnd.Add(time.Hour)),
			expectedErr: errors.ErrIncidentPatchEndDateNotAfterStart,
		},
		{
			name:        "end edited before the stored start",
			endDate:     patchTimePtr(storedStart.Add(-time.Minute)),
			expectedErr: errors.ErrIncidentPatchEndDateNotAfterStart,
		},
		{
			name:        "equal dates",
			startDate:   patchTimePtr(storedStart.Add(time.Hour)),
			endDate:     patchTimePtr(storedStart.Add(time.Hour)),
			expectedErr: errors.ErrIncidentPatchEndDateNotAfterStart,
		},
		{
			name:      "both dates corrected to an earlier window",
			startDate: patchTimePtr(storedStart.Add(-2 * time.Hour)),
			endDate:   patchTimePtr(storedStart.Add(-time.Hour)),
		},
		{
			name:      "start edited inside the stored window",
			startDate: patchTimePtr(storedStart.Add(time.Hour)),
		},
		{
			name:    "end edited after the stored end",
			endDate: patchTimePtr(storedEnd.Add(time.Hour)),
		},
		{
			name: "changed without dates keeps the stored window",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := &db.Incident{
				Type:      event.TypeIncident,
				Impact:    &impact,
				Status:    event.IncidentResolved,
				StartDate: &storedStart,
				EndDate:   &storedEnd,
			}
			incoming := &PatchIncidentData{
				Status:     event.IncidentChanged,
				UpdateDate: storedEnd,
				StartDate:  tc.startDate,
				EndDate:    tc.endDate,
			}

			err := checkPatchData(incoming, stored)

			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestCheckPatchDataOpenIncidentInterval(t *testing.T) {
	storedStart := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	impact := 2

	tests := []struct {
		name        string
		status      event.Status
		startDate   *time.Time
		endDate     *time.Time
		updateDate  time.Time
		expectedErr error
	}{
		{
			name:        "end date before the stored start",
			status:      event.IncidentAnalysing,
			endDate:     patchTimePtr(storedStart.Add(-time.Hour)),
			updateDate:  storedStart.Add(time.Minute),
			expectedErr: errors.ErrIncidentPatchEndDateNotAfterStart,
		},
		{
			name:        "resolution before the effective start",
			status:      event.IncidentResolved,
			updateDate:  storedStart.Add(-time.Minute),
			expectedErr: errors.ErrIncidentPatchResolvedBeforeStart,
		},
		{
			name:        "resolution before an edited start",
			status:      event.IncidentResolved,
			startDate:   patchTimePtr(storedStart.Add(time.Hour)),
			updateDate:  storedStart.Add(time.Minute),
			expectedErr: errors.ErrIncidentPatchResolvedBeforeStart,
		},
		{
			name:        "resolution at the stored start",
			status:      event.IncidentResolved,
			updateDate:  storedStart,
			expectedErr: errors.ErrIncidentPatchResolvedBeforeStart,
		},
		{
			name:       "resolution after the stored start",
			status:     event.IncidentResolved,
			updateDate: storedStart.Add(time.Minute),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := &db.Incident{
				Type:      event.TypeIncident,
				Impact:    &impact,
				Status:    event.IncidentAnalysing,
				StartDate: &storedStart,
			}
			incoming := &PatchIncidentData{
				Status:     tc.status,
				UpdateDate: tc.updateDate,
				StartDate:  tc.startDate,
				EndDate:    tc.endDate,
			}

			err := checkPatchData(incoming, stored)

			if tc.expectedErr != nil {
				require.ErrorIs(t, err, tc.expectedErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestPatchEventInvertedIntervalHandler(t *testing.T) {
	start := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	impact := 2
	title := "Test Incident"

	storedIncident := &db.Incident{
		ID:        113,
		Text:      &title,
		Impact:    &impact,
		Type:      event.TypeIncident,
		Status:    event.IncidentResolved,
		StartDate: &start,
		EndDate:   &end,
	}

	r := initRouterWithStoredEvent(t, storedIncident)

	body := fmt.Sprintf(
		`{"status":"changed","message":"test message","update_date":%q,"start_date":%q,"end_date":%q}`,
		end.Format(time.RFC3339),
		end.Add(-time.Hour).Format(time.RFC3339),
		start.Add(time.Hour).Format(time.RFC3339),
	)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPatch, "/v2/events/113", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"errMsg":"end_date must be after start_date"}`, w.Body.String())
}

func TestPatchEventEqualIntervalHandler(t *testing.T) {
	start := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	end := start.Add(4 * time.Hour)
	impact := 2
	title := "Test Incident"

	storedIncident := &db.Incident{
		ID:        114,
		Text:      &title,
		Impact:    &impact,
		Type:      event.TypeIncident,
		Status:    event.IncidentResolved,
		StartDate: &start,
		EndDate:   &end,
	}

	r := initRouterWithStoredEvent(t, storedIncident)

	edited := start.Add(time.Hour).Format(time.RFC3339)
	body := fmt.Sprintf(
		`{"status":"changed","message":"test message","update_date":%q,"start_date":%q,"end_date":%q}`,
		end.Format(time.RFC3339), edited, edited,
	)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPatch, "/v2/events/114", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"errMsg":"end_date must be after start_date"}`, w.Body.String())
}

func TestPatchEventResolvedBeforeStartHandler(t *testing.T) {
	start := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	impact := 2
	title := "Test Incident"

	storedIncident := &db.Incident{
		ID:        115,
		Text:      &title,
		Impact:    &impact,
		Type:      event.TypeIncident,
		Status:    event.IncidentAnalysing,
		StartDate: &start,
	}

	r := initRouterWithStoredEvent(t, storedIncident)

	body := fmt.Sprintf(
		`{"status":"resolved","message":"test message","update_date":%q}`,
		start.Add(-time.Minute).Format(time.RFC3339),
	)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPatch, "/v2/events/115", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t,
		`{"errMsg":"update_date must be after start_date for a resolved event"}`,
		w.Body.String(),
	)
}
