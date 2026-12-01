package db

import (
	"context"
	"time"
)

// componentOutagesQuery returns impact-3 incident intervals clipped to the
// requested window. Overlaps are resolved in the API layer, so the query only
// clips boundaries and never aggregates.
const componentOutagesQuery = `
SELECT
    icr.component_id,
    GREATEST(i.start_date, $1::timestamp) AS outage_start,
    LEAST(COALESCE(i.end_date, $2::timestamp), $2::timestamp) AS outage_end
FROM incident i
JOIN incident_component_relation icr ON icr.incident_id = i.id
WHERE i.impact = 3
  AND i.deleted_at IS NULL
  AND i.start_date < $2::timestamp
  AND COALESCE(i.end_date, $2::timestamp) > $1::timestamp
  AND COALESCE(i.end_date, $2::timestamp) > i.start_date
ORDER BY icr.component_id, outage_start, outage_end`

// ComponentOutage is one impact-3 outage interval of a component, clipped to
// the requested availability window. End is the window end for ongoing
// incidents.
type ComponentOutage struct {
	ComponentID uint
	Start       time.Time
	End         time.Time
}

// GetComponentOutages loads the outage intervals that intersect [start, end].
func (db *DB) GetComponentOutages(
	ctx context.Context, start, end time.Time,
) ([]ComponentOutage, error) {
	rows, err := db.sql.QueryContext(ctx, componentOutagesQuery, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	outages := make([]ComponentOutage, 0)
	for rows.Next() {
		var (
			componentID int
			startDate   time.Time
			endDate     time.Time
		)
		if err = rows.Scan(&componentID, &startDate, &endDate); err != nil {
			return nil, err
		}
		outages = append(outages, ComponentOutage{
			ComponentID: uint(componentID),
			Start:       startDate,
			End:         endDate,
		})
	}

	return outages, rows.Err()
}
