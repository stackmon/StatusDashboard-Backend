package v2

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

func TestReturn404Handler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.NoRoute(errors.Return404)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "/anyendpoint", nil)
	r.ServeHTTP(w, req)

	assert.Equal(t, 404, w.Code)
	assert.JSONEq(t, `{"errMsg":"page not found"}`, w.Body.String())
}

func TestAvailabilityWindow(t *testing.T) {
	now := time.Date(2026, time.November, 12, 15, 30, 45, 123456789, time.UTC)
	truncatedNow := now.Truncate(time.Second)
	defaultStart := time.Date(2025, time.December, 1, 0, 0, 0, 0, time.UTC)
	withinWindow := truncatedNow.AddDate(0, -3, 0)
	tooEarly := truncatedNow.AddDate(0, -13, 0)
	futureEnd := truncatedNow.AddDate(0, 6, 0)
	yearStart := time.Date(2024, time.November, 15, 0, 0, 0, 0, time.UTC)
	yearEnd := time.Date(2025, time.November, 15, 0, 0, 0, 0, time.UTC)
	oneDayOver := yearEnd.AddDate(0, 0, 1)

	tests := []struct {
		name      string
		start     *time.Time
		end       *time.Time
		wantStart time.Time
		wantEnd   time.Time
		wantErr   error
	}{
		{
			name:      "default window",
			wantStart: defaultStart,
			wantEnd:   truncatedNow,
		},
		{
			name:      "custom window inside the default range",
			start:     &withinWindow,
			end:       &truncatedNow,
			wantStart: withinWindow,
			wantEnd:   truncatedNow,
		},
		{
			name:    "start after end",
			start:   &truncatedNow,
			end:     &withinWindow,
			wantErr: errors.ErrAvailabilityQueryInvalidFormat,
		},
		{
			name:    "window longer than a year",
			start:   &tooEarly,
			wantErr: errors.ErrAvailabilityQueryInvalidFormat,
		},
		{
			name:      "future end is capped at now",
			end:       &futureEnd,
			wantStart: defaultStart,
			wantEnd:   truncatedNow,
		},
		{
			name:      "future end keeps an explicit start",
			start:     &withinWindow,
			end:       &futureEnd,
			wantStart: withinWindow,
			wantEnd:   truncatedNow,
		},
		{
			name:      "twelve months from the fifteenth",
			start:     &yearStart,
			end:       &yearEnd,
			wantStart: yearStart,
			wantEnd:   yearEnd,
		},
		{
			name:    "one day over twelve months",
			start:   &yearStart,
			end:     &oneDayOver,
			wantErr: errors.ErrAvailabilityQueryInvalidFormat,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			start, end, err := availabilityWindow(tc.start, tc.end, now)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.True(t, tc.wantStart.Equal(start), "unexpected window start: %v", start)
			assert.True(t, tc.wantEnd.Equal(end), "unexpected window end: %v", end)
		})
	}
}

func TestAvailabilityMonths(t *testing.T) {
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  []time.Time
	}{
		{
			name:  "months intersected by the window",
			start: time.Date(2026, time.March, 15, 10, 0, 0, 0, time.UTC),
			end:   time.Date(2026, time.May, 2, 0, 0, 0, 0, time.UTC),
			want: []time.Time{
				time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
			},
		},
		{
			name:  "month starting at the window end is not listed",
			start: time.Date(2026, time.March, 15, 10, 0, 0, 0, time.UTC),
			end:   time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
			want: []time.Time{
				time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
				time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
			},
		},
		{
			name:  "window inside a single month",
			start: time.Date(2026, time.March, 15, 10, 0, 0, 0, time.UTC),
			end:   time.Date(2026, time.March, 20, 10, 0, 0, 0, time.UTC),
			want: []time.Time{
				time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, availabilityMonths(tc.start, tc.end))
		})
	}
}

func TestMergeComponentOutages(t *testing.T) {
	at := func(day, hour int) time.Time {
		return time.Date(2026, time.January, day, hour, 0, 0, 0, time.UTC)
	}

	tests := []struct {
		name    string
		outages []db.ComponentOutage
		want    map[uint][]availabilityInterval
	}{
		{
			name: "overlapping intervals are merged",
			outages: []db.ComponentOutage{
				{ComponentID: 1, Start: at(1, 0), End: at(10, 0)},
				{ComponentID: 1, Start: at(5, 0), End: at(15, 0)},
			},
			want: map[uint][]availabilityInterval{
				1: {{start: at(1, 0), end: at(15, 0)}},
			},
		},
		{
			name: "contained interval does not extend the outage",
			outages: []db.ComponentOutage{
				{ComponentID: 1, Start: at(1, 0), End: at(20, 0)},
				{ComponentID: 1, Start: at(5, 0), End: at(10, 0)},
			},
			want: map[uint][]availabilityInterval{
				1: {{start: at(1, 0), end: at(20, 0)}},
			},
		},
		{
			name: "touching intervals are merged",
			outages: []db.ComponentOutage{
				{ComponentID: 1, Start: at(1, 0), End: at(10, 0)},
				{ComponentID: 1, Start: at(10, 0), End: at(15, 0)},
			},
			want: map[uint][]availabilityInterval{
				1: {{start: at(1, 0), end: at(15, 0)}},
			},
		},
		{
			name: "disjoint intervals stay separate",
			outages: []db.ComponentOutage{
				{ComponentID: 1, Start: at(10, 0), End: at(15, 0)},
				{ComponentID: 1, Start: at(1, 0), End: at(5, 0)},
			},
			want: map[uint][]availabilityInterval{
				1: {
					{start: at(1, 0), end: at(5, 0)},
					{start: at(10, 0), end: at(15, 0)},
				},
			},
		},
		{
			name: "multi-component incident stays on each component",
			outages: []db.ComponentOutage{
				{ComponentID: 1, Start: at(1, 0), End: at(5, 0)},
				{ComponentID: 2, Start: at(1, 0), End: at(5, 0)},
				{ComponentID: 1, Start: at(4, 0), End: at(8, 0)},
			},
			want: map[uint][]availabilityInterval{
				1: {{start: at(1, 0), end: at(8, 0)}},
				2: {{start: at(1, 0), end: at(5, 0)}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, mergeComponentOutages(tc.outages))
		})
	}
}

func TestAvailabilityPercentage(t *testing.T) {
	tests := []struct {
		name     string
		downtime time.Duration
		total    time.Duration
		want     float64
	}{
		{name: "no downtime", total: 24 * time.Hour, want: 100},
		{name: "full downtime", downtime: 24 * time.Hour, total: 24 * time.Hour, want: 0},
		{name: "downtime beyond the window is clamped", downtime: 30 * time.Hour, total: 24 * time.Hour, want: 0},
		{name: "zero total keeps 100", downtime: time.Hour, want: 100},
		{name: "rounds to five decimals", downtime: time.Second, total: 3 * time.Second, want: 66.66667},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.InDelta(t, tc.want, availabilityPercentage(tc.downtime, tc.total), 0.000001)
		})
	}
}

func TestBuildMonthlyAvailability(t *testing.T) {
	now := time.Date(2026, time.November, 12, 15, 30, 0, 0, time.UTC)
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -11, 0)
	months := availabilityMonths(start, now)
	require.Len(t, months, 12)

	stDate := time.Date(start.Year(), start.Month(), 21, 0, 0, 0, 0, time.UTC)
	endDate := time.Date(start.Year(), start.Month()+1, 2, 20, 0, 0, 0, time.UTC)
	firstMonthDowntime := time.Date(stDate.Year(), stDate.Month()+1, 1, 0, 0, 0, 0, time.UTC).Sub(stDate)
	secondMonthDowntime := endDate.Sub(time.Date(endDate.Year(), endDate.Month(), 1, 0, 0, 0, 0, time.UTC))
	intervals := []availabilityInterval{{start: stDate, end: endDate}}

	monthDuration := func(year int, month time.Month) time.Duration {
		return time.Date(year, month+1, 1, 0, 0, 0, 0, time.UTC).
			Sub(time.Date(year, month, 1, 0, 0, 0, 0, time.UTC))
	}
	calculateExpectedAvailability := func(downtime, total time.Duration) float64 {
		availability := 100 * (1 - downtime.Seconds()/total.Seconds())
		return math.Round(availability*100000) / 100000
	}
	firstMonthAvailability := calculateExpectedAvailability(
		firstMonthDowntime,
		monthDuration(stDate.Year(), stDate.Month()),
	)
	secondMonthAvailability := calculateExpectedAvailability(
		secondMonthDowntime,
		monthDuration(endDate.Year(), endDate.Month()),
	)

	result := buildMonthlyAvailability(months, start, now, intervals)
	require.Len(t, result, 12)

	for _, item := range result {
		want := 100.0
		switch {
		case item.Year == stDate.Year() && item.Month == int(stDate.Month()):
			want = firstMonthAvailability
		case item.Year == endDate.Year() && item.Month == int(endDate.Month()):
			want = secondMonthAvailability
		}
		assert.InEpsilon(t, want, item.Percentage, 0.0001)
	}

	t.Run("ongoing incident is clipped at the window end", func(t *testing.T) {
		windowStart := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
		windowEnd := windowStart.Add(15*24*time.Hour + 12*time.Hour)
		incidentStart := windowStart.Add(9 * 24 * time.Hour)
		ongoing := []availabilityInterval{{start: incidentStart, end: windowEnd}}

		monthly := buildMonthlyAvailability([]time.Time{windowStart}, windowStart, windowEnd, ongoing)
		require.Len(t, monthly, 1)
		want := calculateExpectedAvailability(windowEnd.Sub(incidentStart), windowEnd.Sub(windowStart))
		assert.InEpsilon(t, want, monthly[0].Percentage, 0.0001)
		assert.Less(t, monthly[0].Percentage, 100.0)
	})

	t.Run("full window outage reports zero", func(t *testing.T) {
		windowStart := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
		windowEnd := windowStart.Add(24 * time.Hour)
		full := []availabilityInterval{{start: windowStart, end: windowEnd}}

		monthly := buildMonthlyAvailability([]time.Time{windowStart}, windowStart, windowEnd, full)
		require.Len(t, monthly, 1)
		assert.InDelta(t, 0.0, monthly[0].Percentage, 0.000001)
	})

	t.Run("zero-length month keeps 100", func(t *testing.T) {
		month := time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC)

		monthly := buildMonthlyAvailability([]time.Time{month}, month, month, nil)
		require.Len(t, monthly, 1)
		assert.InDelta(t, 100.0, monthly[0].Percentage, 0.000001)
	})

	t.Run("ignores downtime outside the window", func(t *testing.T) {
		outside := []availabilityInterval{{
			start: start.AddDate(0, -1, 0),
			end:   start.AddDate(0, -1, 0).Add(time.Hour),
		}}

		for _, item := range buildMonthlyAvailability(months, start, now, outside) {
			assert.InEpsilon(t, 100.0, item.Percentage, 0.0001)
		}
	})
}

func TestSortComponentAvailability(t *testing.T) {
	availability := []MonthlyAvailability{
		{Year: 2025, Month: 12},
		{Year: 2026, Month: 1},
		{Year: 2025, Month: 11},
	}

	sortComponentAvailability(availability)

	assert.Equal(t, []MonthlyAvailability{
		{Year: 2026, Month: 1},
		{Year: 2025, Month: 12},
		{Year: 2025, Month: 11},
	}, availability)
}

func TestValidateEventCreationDescriptionLength(t *testing.T) {
	impact := 1
	system := false

	makeIncident := func(description string) IncidentData {
		return IncidentData{
			Title:       "description boundary test",
			Description: description,
			Impact:      &impact,
			Components:  []int{1},
			StartDate:   time.Now().Add(-time.Hour).UTC(),
			System:      &system,
			Type:        event.TypeIncident,
		}
	}

	t.Run("description with 1500 characters is valid", func(t *testing.T) {
		err := validateEventCreation(makeIncident(strings.Repeat("a", 1500)))
		assert.NoError(t, err)
	})

	t.Run("description with 1501 characters is invalid", func(t *testing.T) {
		err := validateEventCreation(makeIncident(strings.Repeat("a", 1501)))
		require.Error(t, err)
		assert.Equal(t, errors.ErrIncidentDescriptionTooLong, err)
	})
}

func TestCheckPatchDataDescriptionLength(t *testing.T) {
	impact := 2
	stored := &db.Incident{
		Type:   event.TypeIncident,
		Impact: &impact,
	}

	validDesc := strings.Repeat("a", 1500)
	overLongDesc := strings.Repeat("a", 1501)

	testCases := []struct {
		name        string
		description *string
		expectError bool
		expectedErr error
	}{
		{
			name:        "description nil is valid",
			description: nil,
			expectError: false,
		},
		{
			name:        "description with 1500 characters is valid",
			description: &validDesc,
			expectError: false,
		},
		{
			name:        "description with 1501 characters returns ErrIncidentDescriptionTooLong",
			description: &overLongDesc,
			expectError: true,
			expectedErr: errors.ErrIncidentDescriptionTooLong,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			incoming := &PatchIncidentData{
				Status:      event.IncidentDetected,
				Description: tc.description,
			}
			err := checkPatchData(incoming, stored)
			if tc.expectError {
				require.Error(t, err)
				assert.Equal(t, tc.expectedErr, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCheckPatchDataClosedMaintenanceStatus(t *testing.T) {
	impact := 0
	endDate := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name        string
		stored      event.Status
		incoming    event.Status
		expectedErr error
	}{
		{
			name:     "planned maintenance can start",
			stored:   event.MaintenancePlanned,
			incoming: event.MaintenanceInProgress,
		},
		{
			name:     "in-progress maintenance can complete",
			stored:   event.MaintenanceInProgress,
			incoming: event.MaintenanceCompleted,
		},
		{
			name:        "completed maintenance cannot go back to planned",
			stored:      event.MaintenanceCompleted,
			incoming:    event.MaintenancePlanned,
			expectedErr: errors.ErrIncidentPatchClosedMaintenanceStatus,
		},
		{
			name:        "cancelled maintenance cannot start",
			stored:      event.MaintenanceCancelled,
			incoming:    event.MaintenanceInProgress,
			expectedErr: errors.ErrIncidentPatchClosedMaintenanceStatus,
		},
		{
			name:     "completed maintenance can be cancelled",
			stored:   event.MaintenanceCompleted,
			incoming: event.MaintenanceCancelled,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := &db.Incident{
				Type:    event.TypeMaintenance,
				Impact:  &impact,
				EndDate: &endDate,
				Status:  tc.stored,
			}
			incoming := &PatchIncidentData{
				Status:     tc.incoming,
				UpdateDate: endDate.Add(time.Hour),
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

// TestCheckPatchDataTypeChangeForbidden verifies that PATCH rejects any attempt
// to change the event type.
func TestCheckPatchDataTypeChangeForbidden(t *testing.T) {
	impact := 2
	stored := &db.Incident{
		Type:   event.TypeIncident,
		Impact: &impact,
	}

	testCases := []struct {
		name        string
		incomingTyp string
		expectError bool
	}{
		{
			name:        "type omitted is valid",
			incomingTyp: "",
			expectError: false,
		},
		{
			name:        "unchanged type is valid",
			incomingTyp: event.TypeIncident,
			expectError: false,
		},
		{
			name:        "incident to maintenance returns ErrIncidentPatchTypeForbidden",
			incomingTyp: event.TypeMaintenance,
			expectError: true,
		},
		{
			name:        "incident to info returns ErrIncidentPatchTypeForbidden",
			incomingTyp: event.TypeInformation,
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			incoming := &PatchIncidentData{
				Status: event.IncidentDetected,
				Type:   tc.incomingTyp,
			}
			err := checkPatchData(incoming, stored)
			if tc.expectError {
				require.Error(t, err)
				assert.Equal(t, errors.ErrIncidentPatchTypeForbidden, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestPatchEventTypeChangeHandler verifies that PATCH /v2/events/:eventID returns HTTP 400
// when the request tries to change the event type.
func TestPatchEventTypeChangeHandler(t *testing.T) {
	impact := 2
	testTime := time.Now().UTC().Add(-time.Hour)
	storedIncident := &db.Incident{
		ID:        112,
		Text:      &[]string{"Test Incident"}[0],
		Impact:    &impact,
		Type:      event.TypeIncident,
		StartDate: &testTime,
	}

	r := initRouterWithStoredEvent(t, storedIncident)

	updateDate := time.Now().UTC().Format(time.RFC3339)
	body := fmt.Sprintf(
		`{"status":"detecting","message":"test message","update_date":%q,"type":"maintenance"}`,
		updateDate,
	)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPatch, "/v2/events/112", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
}

// TestPatchEventDescriptionTooLongHandler verifies that PATCH /v2/events/:eventID returns HTTP 400
// when the incoming description exceeds the 1500-character maximum.
func TestPatchEventDescriptionTooLongHandler(t *testing.T) {
	impact := 2
	testTime := time.Now().UTC().Add(-time.Hour)
	storedIncident := &db.Incident{
		ID:        111,
		Text:      &[]string{"Test Incident"}[0],
		Impact:    &impact,
		Type:      event.TypeIncident,
		StartDate: &testTime,
	}

	r := initRouterWithStoredEvent(t, storedIncident)

	overLongDesc := strings.Repeat("a", 1501)
	updateDate := time.Now().UTC().Format(time.RFC3339)
	body := fmt.Sprintf(
		`{"status":"detecting","message":"test message","update_date":%q,"description":%q}`,
		updateDate, overLongDesc,
	)

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodPatch, "/v2/events/111", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.JSONEq(t, `{"errMsg":"event description should be 1500 characters or fewer"}`, w.Body.String())
}

func TestCheckPatchDataResolvedAgainstStartDate(t *testing.T) {
	start := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	impact := 2

	tests := []struct {
		name       string
		storedDate *time.Time
		status     event.Status
		updateDate time.Time
		expected   error
	}{
		{
			name:       "resolution at the start date is rejected",
			storedDate: &start,
			status:     event.IncidentResolved,
			updateDate: start,
			expected:   errors.ErrIncidentPatchResolvedBeforeStart,
		},
		{
			name:       "resolution after the start date is accepted",
			storedDate: &start,
			status:     event.IncidentResolved,
			updateDate: start.Add(time.Minute),
		},
		{
			name:       "resolution before the start date is rejected",
			storedDate: &start,
			status:     event.IncidentResolved,
			updateDate: start.Add(-time.Minute),
			expected:   errors.ErrIncidentPatchResolvedBeforeStart,
		},
		{
			name:       "an earlier update date is valid for another status",
			storedDate: &start,
			status:     event.IncidentAnalysing,
			updateDate: start.Add(-time.Minute),
		},
		{
			name:       "an event without a start date is not checked",
			status:     event.IncidentResolved,
			updateDate: start.Add(-time.Minute),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := &db.Incident{Type: event.TypeIncident, Impact: &impact, StartDate: tc.storedDate}
			incoming := &PatchIncidentData{Status: tc.status, UpdateDate: tc.updateDate}

			err := checkPatchData(incoming, stored)

			if tc.expected != nil {
				require.ErrorIs(t, err, tc.expected)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestCheckPatchDataEndDateAgainstStartDate(t *testing.T) {
	start := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	early := start.Add(-time.Minute)
	later := start.Add(time.Hour)
	impact := 0

	tests := []struct {
		name        string
		storedType  string
		stored      event.Status
		incoming    event.Status
		endDate     *time.Time
		expectedErr error
	}{
		{
			name:        "maintenance end_date before start_date is rejected",
			storedType:  event.TypeMaintenance,
			stored:      event.MaintenancePlanned,
			incoming:    event.MaintenancePlanned,
			endDate:     &early,
			expectedErr: errors.ErrIncidentPatchEndDateBeforeStart,
		},
		{
			name:        "info end_date before start_date is rejected",
			storedType:  event.TypeInformation,
			stored:      event.InfoPlanned,
			incoming:    event.InfoActive,
			endDate:     &early,
			expectedErr: errors.ErrIncidentPatchEndDateBeforeStart,
		},
		{
			name:       "maintenance end_date after start_date is accepted",
			storedType: event.TypeMaintenance,
			stored:     event.MaintenancePlanned,
			incoming:   event.MaintenancePlanned,
			endDate:    &later,
		},
		{
			name:       "info end_date at start_date is accepted",
			storedType: event.TypeInformation,
			stored:     event.InfoPlanned,
			incoming:   event.InfoActive,
			endDate:    &start,
		},
		{
			name:       "omitted end_date is accepted",
			storedType: event.TypeMaintenance,
			stored:     event.MaintenancePlanned,
			incoming:   event.MaintenancePlanned,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stored := &db.Incident{
				Type:      tc.storedType,
				Impact:    &impact,
				Status:    tc.stored,
				StartDate: &start,
			}
			incoming := &PatchIncidentData{
				Status:     tc.incoming,
				UpdateDate: later,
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
