package v2

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stackmon/otc-status-dashboard/internal/db"
)

func summaryTestComponent(id uint, createdAt, deletedAt *time.Time) db.Component {
	return db.Component{
		ID:        id,
		Name:      "component",
		CreatedAt: createdAt,
		DeletedAt: deletedAt,
	}
}

func timePointer(value time.Time) *time.Time {
	return &value
}

func assertMonthsNewestFirst(t *testing.T, months []MonthlyAvailability) {
	t.Helper()

	for i := 1; i < len(months); i++ {
		newer, older := months[i-1], months[i]
		assert.True(t,
			newer.Year > older.Year || (newer.Year == older.Year && newer.Month > older.Month),
			"month %d-%02d must come after %d-%02d",
			newer.Year, newer.Month, older.Year, older.Month,
		)
	}
}

func TestAvailabilitySummaryWindow(t *testing.T) {
	t.Run("trailing six months ending with the current one", func(t *testing.T) {
		now := time.Date(2026, time.November, 12, 15, 30, 45, 123456789, time.UTC)

		start, end := availabilitySummaryWindow(now)

		assert.Equal(t, time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), start)
		assert.Equal(t, now.Truncate(time.Second), end)
		assert.Zero(t, end.Nanosecond(), "window end is truncated to seconds")

		months := summaryMonths(end)
		require.Len(t, months, availabilitySummaryWindowMonths)
		assert.Equal(t, time.Date(2026, time.November, 1, 0, 0, 0, 0, time.UTC), months[0])
		assert.Equal(t, time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC), months[5])
		assertMonthsNewestFirst(t, monthlyAvailabilityFromMonths(months))
	})

	t.Run("window crosses the year boundary", func(t *testing.T) {
		now := time.Date(2026, time.January, 15, 0, 0, 0, 0, time.UTC)

		start, end := availabilitySummaryWindow(now)

		assert.Equal(t, time.Date(2025, time.August, 1, 0, 0, 0, 0, time.UTC), start)
		assert.Equal(t, now, end)

		months := summaryMonths(end)
		require.Len(t, months, 6)
		assert.Equal(t, time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC), months[0])
		assert.Equal(t, time.Date(2025, time.August, 1, 0, 0, 0, 0, time.UTC), months[5])
	})

	t.Run("exactly the first instant of a month still has six labels", func(t *testing.T) {
		now := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
		start, end := availabilitySummaryWindow(now)

		summary := buildAvailabilitySummary(
			[]db.Component{summaryTestComponent(1, nil, nil)}, nil, start, end,
		)

		require.Len(t, summary.Monthly, 6, "the summary always reports six months")
		assert.Equal(t, 2026, summary.Monthly[0].Year)
		assert.Equal(t, int(time.December), summary.Monthly[0].Month)
		assert.InDelta(t, 100.0, summary.Monthly[0].Percentage, 0.000001,
			"the current month has a zero denominator at its first instant")
		assert.InDelta(t, 100.0, summary.Percentage, 0.000001)
		assert.Equal(t, 6, summary.Window.Months)
	})
}

// monthlyAvailabilityFromMonths keeps the ordering assertions readable while
// reusing the month label shape of the response.
func monthlyAvailabilityFromMonths(months []time.Time) []MonthlyAvailability {
	monthly := make([]MonthlyAvailability, len(months))
	for i, month := range months {
		monthly[i] = MonthlyAvailability{Year: month.Year(), Month: int(month.Month())}
	}
	return monthly
}

func TestComponentActiveInMonth(t *testing.T) {
	monthEnd := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	duringMonth := time.Date(2026, time.November, 10, 9, 0, 0, 0, time.UTC)
	beforeMonth := time.Date(2026, time.October, 31, 9, 0, 0, 0, time.UTC)
	afterMonthEnd := monthEnd.Add(time.Hour)

	tests := []struct {
		name      string
		createdAt *time.Time
		deletedAt *time.Time
		want      bool
	}{
		{
			name: "legacy component without lifecycle timestamps stays active",
			want: true,
		},
		{
			name:      "created before the month is active",
			createdAt: timePointer(beforeMonth),
			want:      true,
		},
		{
			name:      "created during the month counts for the whole month",
			createdAt: timePointer(duringMonth),
			want:      true,
		},
		{
			name:      "created exactly at month end is not active yet",
			createdAt: timePointer(monthEnd),
			want:      false,
		},
		{
			name:      "created after month end is not active",
			createdAt: timePointer(afterMonthEnd),
			want:      false,
		},
		{
			name:      "deleted during the month is excluded from the whole month",
			deletedAt: timePointer(duringMonth),
			want:      false,
		},
		{
			name:      "deleted at month end survived the whole month",
			deletedAt: timePointer(monthEnd),
			want:      true,
		},
		{
			name:      "deleted before the month is not active",
			deletedAt: timePointer(beforeMonth),
			want:      false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			comp := summaryTestComponent(1, tc.createdAt, tc.deletedAt)
			assert.Equal(t, tc.want, componentActiveInMonth(comp, monthEnd))
		})
	}
}

func TestBuildAvailabilitySummaryEmpty(t *testing.T) {
	end := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	summary := buildAvailabilitySummary(nil, nil, start, end)

	assert.Equal(t, AvailabilityWindow{Start: start, End: end, Months: 6}, summary.Window)
	assert.InDelta(t, 100.0, summary.Percentage, 0.000001)
	assert.Zero(t, summary.ComponentsTotal)
	assert.Zero(t, summary.ComponentsAffected)
	require.Len(t, summary.Monthly, 6)
	assertMonthsNewestFirst(t, summary.Monthly)

	for _, month := range summary.Monthly {
		assert.InDelta(t, 100.0, month.Percentage, 0.000001)
	}
}

func TestBuildAvailabilitySummaryLifecycle(t *testing.T) {
	end := time.Date(2026, time.June, 15, 12, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	created := time.Date(2026, time.April, 10, 9, 0, 0, 0, time.UTC)
	deleted := time.Date(2026, time.May, 10, 9, 0, 0, 0, time.UTC)

	components := []db.Component{
		summaryTestComponent(1, &created, nil),
		summaryTestComponent(2, nil, &deleted),
	}
	outages := []db.ComponentOutage{{
		ComponentID: 1,
		Start:       time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC),
		End:         time.Date(2026, time.April, 16, 0, 0, 0, 0, time.UTC),
	}}

	summary := buildAvailabilitySummary(components, outages, start, end)

	require.Len(t, summary.Monthly, 6)
	assertMonthsNewestFirst(t, summary.Monthly)

	percentages := map[string]float64{}
	for _, month := range summary.Monthly {
		percentages[time.Month(month.Month).String()] = month.Percentage
	}

	// June: only component 1 is active; half a month of window, no outage.
	assert.InDelta(t, 100.0, percentages["June"], 0.000001)
	// May: component 2 was deleted during May, so it contributes to no part of
	// that month; only component 1 remains.
	assert.InDelta(t, 100.0, percentages["May"], 0.000001)
	// April: both components count for the whole month, although component 1
	// was created mid-month. 15 days of downtime over 2 * 30 days.
	assert.InDelta(t, 75.0, percentages["April"], 0.000001)
	assert.InDelta(t, 100.0, percentages["March"], 0.000001)
	assert.InDelta(t, 100.0, percentages["February"], 0.000001)
	assert.InDelta(t, 100.0, percentages["January"], 0.000001)

	assert.Equal(t, 2, summary.ComponentsTotal)
	assert.Equal(t, 1, summary.ComponentsAffected)

	// Overall availability is weighted by component-time, not by averaging the
	// monthly percentages: 15 days of downtime over 195.5 component-days.
	assert.InEpsilon(t, 92.32737, summary.Percentage, 0.00001)
}

func TestBuildAvailabilitySummaryDeletionDropsMonthDowntime(t *testing.T) {
	end := time.Date(2026, time.June, 15, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	created := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	deleted := time.Date(2026, time.May, 10, 9, 0, 0, 0, time.UTC)

	components := []db.Component{
		// Deleted mid-May: excluded from all of May, including its outage.
		summaryTestComponent(1, &created, &deleted),
		summaryTestComponent(2, nil, nil),
	}
	outages := []db.ComponentOutage{{
		ComponentID: 1,
		Start:       time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
		End:         time.Date(2026, time.May, 20, 0, 0, 0, 0, time.UTC),
	}}

	summary := buildAvailabilitySummary(components, outages, start, end)

	for _, month := range summary.Monthly {
		assert.InDelta(t, 100.0, month.Percentage, 0.000001,
			"month %d-%02d must stay at 100", month.Year, month.Month)
	}
	assert.Equal(t, 2, summary.ComponentsTotal, "component 1 is still active in earlier months")
	assert.Zero(t, summary.ComponentsAffected)
}

func TestBuildAvailabilitySummaryMergesOverlappingOutages(t *testing.T) {
	end := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC)

	components := []db.Component{summaryTestComponent(1, nil, nil)}
	outages := []db.ComponentOutage{
		{
			ComponentID: 1,
			Start:       time.Date(2026, time.June, 1, 0, 0, 0, 0, time.UTC),
			End:         time.Date(2026, time.June, 10, 0, 0, 0, 0, time.UTC),
		},
		{
			ComponentID: 1,
			Start:       time.Date(2026, time.June, 5, 0, 0, 0, 0, time.UTC),
			End:         time.Date(2026, time.June, 20, 0, 0, 0, 0, time.UTC),
		},
	}

	summary := buildAvailabilitySummary(components, outages, start, end)

	require.Len(t, summary.Monthly, 6)
	assert.Equal(t, int(time.July), summary.Monthly[0].Month)
	assert.InDelta(t, 100.0, summary.Monthly[0].Percentage, 0.000001,
		"the zero-length current month keeps 100")

	june := summary.Monthly[1]
	require.Equal(t, int(time.June), june.Month)
	// The union is 19 days, not the 24 days obtained by summing the rows.
	assert.InEpsilon(t, 36.66667, june.Percentage, 0.00001)

	for _, month := range summary.Monthly[2:] {
		assert.InDelta(t, 100.0, month.Percentage, 0.000001)
	}

	assert.Equal(t, 1, summary.ComponentsTotal)
	assert.Equal(t, 1, summary.ComponentsAffected)
}

func TestBuildAvailabilitySummaryOverallUsesRawDurations(t *testing.T) {
	end := time.Date(2026, time.June, 16, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	components := []db.Component{summaryTestComponent(1, nil, nil)}
	outages := []db.ComponentOutage{{
		ComponentID: 1,
		Start:       time.Date(2026, time.May, 1, 0, 0, 0, 0, time.UTC),
		End:         time.Date(2026, time.May, 16, 12, 0, 0, 0, time.UTC),
	}}

	summary := buildAvailabilitySummary(components, outages, start, end)

	require.Len(t, summary.Monthly, 6)
	assert.InDelta(t, 100.0, summary.Monthly[0].Percentage, 0.000001, "June is unaffected")
	assert.InDelta(t, 50.0, summary.Monthly[1].Percentage, 0.000001,
		"May has 15.5 days of downtime over a 31-day month")

	// 15.5 days over 166 component-days. Averaging the monthly percentages
	// would produce 75, which the weighted calculation must not do.
	assert.InEpsilon(t, 90.66265, summary.Percentage, 0.00001)
	assert.NotEqual(t, 75.0, summary.Percentage)
}

func TestBuildAvailabilitySummaryComponentWithoutIncidents(t *testing.T) {
	end := time.Date(2026, time.June, 15, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

	summary := buildAvailabilitySummary(
		[]db.Component{summaryTestComponent(1, nil, nil)}, nil, start, end,
	)

	for _, month := range summary.Monthly {
		assert.InDelta(t, 100.0, month.Percentage, 0.000001)
	}
	assert.Equal(t, 1, summary.ComponentsTotal)
	assert.Zero(t, summary.ComponentsAffected)
	assert.InDelta(t, 100.0, summary.Percentage, 0.000001)
}
