package v2

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	apiErrors "github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/db"
)

// availabilitySummaryWindowMonths is the fixed number of calendar months in a
// GET /v2/availability/summary response: the current month plus the five
// previous ones.
const availabilitySummaryWindowMonths = 6

// AvailabilitySummary is the platform-level availability report returned by
// GET /v2/availability/summary.
type AvailabilitySummary struct {
	Window             AvailabilityWindow    `json:"window"`
	Percentage         float64               `json:"percentage"`
	ComponentsTotal    int                   `json:"components_total"`
	ComponentsAffected int                   `json:"components_affected"`
	Monthly            []MonthlyAvailability `json:"monthly"`
}

// GetAvailabilitySummaryHandler reports platform availability for the trailing
// six calendar months, ending at the request time. Public, no parameters.
func GetAvailabilitySummaryHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve platform availability summary")

		start, end := availabilitySummaryWindow(time.Now().UTC())

		ctx := c.Request.Context()

		// The lifecycle rule below needs soft-deleted rows too, so this query
		// must not filter on deleted_at.
		components, err := dbInst.GetComponentsWithValues(ctx)
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		outages, err := dbInst.GetComponentOutages(ctx, start, end)
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.JSON(http.StatusOK, buildAvailabilitySummary(components, outages, start, end))
	}
}

// availabilitySummaryWindow resolves the summary window: the six calendar
// months ending with the month of now. now is truncated to seconds; the
// current month is partial because the window ends at the request time.
func availabilitySummaryWindow(now time.Time) (time.Time, time.Time) {
	now = now.UTC().Truncate(time.Second)

	currentMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)

	return currentMonth.AddDate(0, -(availabilitySummaryWindowMonths - 1), 0), now
}

// summaryMonths lists the summary month labels, newest first. The current month
// is always the first label, even when the window has no overlap with it.
func summaryMonths(end time.Time) []time.Time {
	currentMonth := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, time.UTC)

	months := make([]time.Time, 0, availabilitySummaryWindowMonths)
	for i := range availabilitySummaryWindowMonths {
		months = append(months, currentMonth.AddDate(0, -i, 0))
	}

	return months
}

// componentActiveInMonth reports whether comp contributes to the whole month
// ending at monthEnd. A component created during a month counts for that
// entire month; a component deleted during a month does not. A deletion
// exactly at monthEnd means the component survived the month. Nil timestamps
// are legacy rows and stay active so they are never silently dropped.
func componentActiveInMonth(comp db.Component, monthEnd time.Time) bool {
	if comp.CreatedAt != nil && !comp.CreatedAt.Before(monthEnd) {
		return false
	}

	if comp.DeletedAt != nil && comp.DeletedAt.Before(monthEnd) {
		return false
	}

	return true
}

// buildAvailabilitySummary aggregates component outages into a platform-level
// report. Each month's denominator is the number of active components times the
// part of the month inside the window. An incident shared by several components
// counts once per affected component. Overall availability is derived from the
// raw duration sums, so it is not an average of the rounded monthly values.
func buildAvailabilitySummary(
	components []db.Component,
	outages []db.ComponentOutage,
	start, end time.Time,
) AvailabilitySummary {
	months := summaryMonths(end)
	outagesByComponent := mergeComponentOutages(outages)

	activeComponents := make(map[uint]struct{}, len(components))
	affectedComponents := make(map[uint]struct{}, len(components))

	monthly := make([]MonthlyAvailability, 0, len(months))

	var totalDowntime, totalDuration time.Duration

	for _, month := range months {
		monthStart := month
		monthEnd := month.AddDate(0, 1, 0)
		windowStart := laterTime(monthStart, start)
		windowEnd := earlierTime(monthEnd, end)
		overlap := overlapDuration(monthStart, monthEnd, start, end)

		var (
			monthDowntime  time.Duration
			componentCount int
		)

		for _, comp := range components {
			if !componentActiveInMonth(comp, monthEnd) {
				continue
			}

			componentCount++
			activeComponents[comp.ID] = struct{}{}

			downtime := downtimeOverlap(outagesByComponent[comp.ID], windowStart, windowEnd)
			if downtime > 0 {
				affectedComponents[comp.ID] = struct{}{}
				monthDowntime += downtime
			}
		}

		monthDuration := time.Duration(componentCount) * overlap
		totalDowntime += monthDowntime
		totalDuration += monthDuration

		monthly = append(monthly, MonthlyAvailability{
			Year:       month.Year(),
			Month:      int(month.Month()),
			Percentage: availabilityPercentage(monthDowntime, monthDuration),
		})
	}

	return AvailabilitySummary{
		Window: AvailabilityWindow{
			Start:  start,
			End:    end,
			Months: len(months),
		},
		Percentage:         availabilityPercentage(totalDowntime, totalDuration),
		ComponentsTotal:    len(activeComponents),
		ComponentsAffected: len(affectedComponents),
		Monthly:            monthly,
	}
}
