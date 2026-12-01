package db

import (
	"context"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/stackmon/otc-status-dashboard/ent/incident"
)

// getEventsByType lists events of a single type with their update history.
func (db *DB) getEventsByType(
	ctx context.Context, eventType incident.Type, order entsql.OrderTermOption,
) ([]*Incident, error) {
	// incident_status has no Ent edge, so the events and their history are read
	// in two statements; one transaction keeps them on the same snapshot.
	tx, err := db.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.rollback() }()

	rows, err := tx.client.Incident.Query().
		Where(incident.TypeEQ(eventType)).
		Order(incident.ByID(order)).
		All(ctx)
	if err != nil {
		return nil, err
	}

	incidents := make([]*Incident, 0, len(rows))
	for _, row := range rows {
		incidents = append(incidents, incidentFromEnt(row))
	}

	grouped, err := loadIncidentStatuses(ctx, tx.client, incidentIDs(rows))
	if err != nil {
		return nil, err
	}
	attachStatuses(incidents, grouped)

	return incidents, nil
}
