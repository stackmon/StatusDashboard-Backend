package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"

	// Registered for its side effect: sql.Open("pgx", ...) needs the pgx database/sql driver.
	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/stackmon/otc-status-dashboard/ent"
	"github.com/stackmon/otc-status-dashboard/ent/component"
	"github.com/stackmon/otc-status-dashboard/ent/componentattr"
	"github.com/stackmon/otc-status-dashboard/ent/incident"
	"github.com/stackmon/otc-status-dashboard/ent/incidentstatus"
	"github.com/stackmon/otc-status-dashboard/ent/predicate"
	"github.com/stackmon/otc-status-dashboard/internal/conf"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

// Connection pool defaults.
const (
	PublicAccess      = false
	AuthorizedAccess  = true
	dbMaxOpenConns    = 25
	dbMaxIdleConns    = 10
	dbConnMaxLifetime = 5 * time.Minute
	dbConnMaxIdleTime = 30 * time.Second
)

// DB is the storage facade over the Ent client and its connection pool.
type DB struct {
	sql *sql.DB
	e   *ent.Client
}

func New(c *conf.Config) (*DB, error) {
	sqlDB, err := sql.Open("pgx", c.DB)
	if err != nil {
		return nil, err
	}

	sqlDB.SetMaxOpenConns(dbMaxOpenConns)
	sqlDB.SetMaxIdleConns(dbMaxIdleConns)
	sqlDB.SetConnMaxLifetime(dbConnMaxLifetime)
	sqlDB.SetConnMaxIdleTime(dbConnMaxIdleTime)

	e := ent.NewClient(ent.Driver(entsql.OpenDB(dialect.Postgres, sqlDB)))

	return &DB{sql: sqlDB, e: e}, nil
}

func (db *DB) Close() error {
	return db.sql.Close()
}

func (db *DB) Ping(ctx context.Context) error {
	return db.sql.PingContext(ctx)
}

type IncidentsParams struct {
	Types        []string
	Status       *event.Status
	StartDate    *time.Time
	EndDate      *time.Time
	Impact       *int
	IsSystem     *bool
	ComponentIDs []int
	LastCount    int
	IsActive     *bool
	Limit        *int
	Page         *int
}

func applyEventsFilters(params *IncidentsParams, isAuth bool) ([]predicate.Incident, error) {
	var preds []predicate.Incident

	if params.Types != nil {
		types := make([]incident.Type, 0, len(params.Types))
		for _, t := range params.Types {
			types = append(types, incident.Type(t))
		}
		preds = append(preds, incident.TypeIn(types...))
	}

	if params.Impact != nil {
		preds = append(preds, incident.ImpactEQ(*params.Impact))
	}

	if params.IsSystem != nil {
		preds = append(preds, incident.SystemEQ(*params.IsSystem))
	}

	if len(params.ComponentIDs) > 0 {
		preds = append(preds, incident.HasComponentsWith(component.IDIn(params.ComponentIDs...)))
	}

	// it's a special case for active events
	if params.IsActive != nil {
		if !*params.IsActive {
			return nil, ErrDBIncidentFilterActiveFalse //nolint:wrapcheck
		}
		currentTime := time.Now().UTC()
		preds = append(preds, incident.Or(
			incident.EndDateIsNil(),
			incident.And(
				incident.StartDateLTE(currentTime),
				incident.EndDateGTE(currentTime),
				incident.StatusNotIn(
					string(event.IncidentResolved),
					string(event.MaintenanceCompleted),
					string(event.MaintenanceCancelled),
					string(event.MaintenancePendingReview),
					string(event.MaintenanceReviewed),
					string(event.InfoCompleted),
					string(event.InfoCancelled),
				),
			),
		))
	}

	if params.Status != nil {
		preds = append(preds, incident.StatusEQ(string(*params.Status)))
	}

	switch {
	case params.StartDate != nil && params.EndDate != nil:
		preds = append(preds,
			incident.StartDateGTE(*params.StartDate),
			incident.EndDateLTE(*params.EndDate))
	case params.StartDate != nil && params.EndDate == nil:
		preds = append(preds, incident.StartDateGTE(*params.StartDate))
	case params.EndDate != nil && params.StartDate == nil:
		preds = append(preds, incident.EndDateLTE(*params.EndDate))
	}

	if !isAuth {
		preds = append(preds, publicEventPredicates()...)
	}

	return preds, nil
}

// publicEventPredicates hides maintenance awaiting review and cancelled
// maintenance that never reached a public status.
func publicEventPredicates() []predicate.Incident {
	return []predicate.Incident{
		incident.Not(incident.And(
			incident.TypeEQ(incident.TypeMaintenance),
			incident.StatusIn(
				string(event.MaintenancePendingReview),
				string(event.MaintenanceReviewed),
			),
		)),
		incident.Not(incident.And(
			incident.TypeEQ(incident.TypeMaintenance),
			incident.StatusEQ(string(event.MaintenanceCancelled)),
			noPublicStatus(),
		)),
	}
}

// noPublicStatus matches events without any public maintenance update. Ent has no
// edge to incident_status (production carries no foreign key on it), so the
// correlated subquery stays raw.
func noPublicStatus() predicate.Incident {
	return func(s *entsql.Selector) {
		s.Where(entsql.P(func(b *entsql.Builder) {
			b.WriteString(`NOT EXISTS (SELECT 1 FROM "incident_status" WHERE ` +
				`"incident_status"."incident_id" = "incident"."id" AND "incident_status"."status" IN (`)
			b.Args(
				string(event.MaintenancePlanned),
				string(event.MaintenanceInProgress),
				string(event.MaintenanceModified),
				string(event.MaintenanceCompleted),
			)
			b.WriteString("))")
		}))
	}
}

// GetEventsWithCount retrieves events based on the provided parameters, with pagination and total count.
func (db *DB) GetEventsWithCount(
	ctx context.Context, isAuth bool, params ...*IncidentsParams,
) ([]*Incident, int64, error) {
	return db.getEventsWithCount(ctx, db.e, isAuth, params...)
}

func (db *DB) getEventsWithCount(
	ctx context.Context, c *ent.Client, isAuth bool, params ...*IncidentsParams,
) ([]*Incident, int64, error) {
	var param IncidentsParams
	if len(params) > 0 && params[0] != nil {
		param = *params[0]
	}

	preds, err := applyEventsFilters(&param, isAuth)
	if err != nil {
		return nil, 0, err
	}

	// Get total count before applying limit and offset.
	count, err := c.Incident.Query().Where(preds...).Count(ctx)
	if err != nil {
		return nil, 0, err
	}
	total := int64(count)

	query := c.Incident.Query().
		Where(preds...).
		WithComponents(func(q *ent.ComponentQuery) {
			q.Select(component.FieldID, component.FieldName)
			q.WithAttributes()
		}).
		Order(incident.ByStartDate(entsql.OrderDesc()))

	switch {
	case param.Limit != nil && *param.Limit > 0:
		query = query.Limit(*param.Limit)
		if param.Page != nil && *param.Page > 1 {
			// Compute in 64 bits: the int product overflows for large pages.
			offset := int64(*param.Page-1) * int64(*param.Limit)
			if offset > math.MaxInt {
				return nil, 0, fmt.Errorf("pagination offset %d exceeds the supported range", offset)
			}
			query = query.Offset(int(offset))
		}
	case param.LastCount > 0:
		query = query.Limit(param.LastCount)
	}

	rows, err := query.All(ctx)
	if err != nil {
		return nil, 0, err
	}

	events := make([]*Incident, 0, len(rows))
	for _, row := range rows {
		events = append(events, incidentFromEnt(row))
	}

	grouped, err := statusesByIncident(ctx, c, incidentIDs(rows))
	if err != nil {
		return nil, 0, err
	}
	attachStatuses(events, grouped)

	return events, total, nil
}

// GetEvents retrieves events based on the provided parameters.
// This is a wrapper around GetEventsWithCount for backward compatibility.
func (db *DB) GetEvents(ctx context.Context, isAuth bool, params ...*IncidentsParams) ([]*Incident, error) {
	events, _, err := db.GetEventsWithCount(ctx, isAuth, params...)
	return events, err
}

// GetEventsInternal retrieves all events for internal use (no filtering by auth).
func (db *DB) GetEventsInternal(ctx context.Context, params ...*IncidentsParams) ([]*Incident, error) {
	return db.GetEvents(ctx, AuthorizedAccess, params...)
}

// GetEventsInternalTx retrieves all events through tx. A transaction that holds
// an advisory lock needs this variant to observe rows committed by the previous
// lock holder instead of a stale snapshot from another connection.
func (db *DB) GetEventsInternalTx(
	ctx context.Context, tx *Tx, params ...*IncidentsParams,
) ([]*Incident, error) {
	events, _, err := db.getEventsWithCount(ctx, db.clientFor(tx), AuthorizedAccess, params...)
	return events, err
}

func (db *DB) GetIncident(ctx context.Context, id int) (*Incident, error) {
	return db.getIncidentTx(ctx, nil, id)
}

// getIncidentTx reads an incident with its components and statuses through tx,
// or through the pool when tx is nil.
func (db *DB) getIncidentTx(ctx context.Context, tx *Tx, id int) (*Incident, error) {
	c := db.clientFor(tx)
	e, err := c.Incident.Query().
		Where(incident.IDEQ(id)).
		WithComponents(func(q *ent.ComponentQuery) {
			q.Select(component.FieldID, component.FieldName)
			q.WithAttributes()
		}).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrDBIncidentDSNotExist
		}
		return nil, err
	}

	inc := incidentFromEnt(e)

	statuses, err := c.IncidentStatus.Query().
		Where(incidentstatus.IncidentID(e.ID)).
		Order(incidentstatus.ByID(entsql.OrderAsc())).
		All(ctx)

	if err != nil {
		return nil, err
	}
	inc.Statuses = make([]IncidentStatus, 0, len(statuses))
	for _, status := range statuses {
		inc.Statuses = append(inc.Statuses, incidentStatusFromEnt(status))
	}

	return inc, nil
}

// WithTx runs fn inside a single transaction on the shared connection pool.
// Callers use it to write a business change and enqueue its notification atomically.
func (db *DB) WithTx(ctx context.Context, fn func(tx *Tx) error) error {
	tx, err := db.begin(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.rollback() }()

	if err = fn(tx); err != nil {
		return err
	}
	return tx.commit()
}

// SaveIncidentTx creates an incident using the provided transaction.
func (db *DB) SaveIncidentTx(ctx context.Context, tx *Tx, inc *Incident) (uint, error) {
	if inc.Text == nil || *inc.Text == "" {
		return 0, ErrIncidentTextRequired
	}

	c := db.clientFor(tx)

	now := time.Now().UTC()
	createdAt := now
	if inc.CreatedAt != nil {
		createdAt = *inc.CreatedAt
	}
	modifiedAt := now
	if inc.ModifiedAt != nil {
		modifiedAt = *inc.ModifiedAt
	}

	inc.CreatedAt = &createdAt
	inc.ModifiedAt = &modifiedAt

	create := c.Incident.Create().
		SetText(*inc.Text).
		SetStartDate(valueOr(inc.StartDate, now)).
		SetImpact(valueOr(inc.Impact, 0)).
		SetSystem(inc.System).
		SetType(incident.Type(inc.Type)).
		SetCreatedAt(createdAt).
		SetModifiedAt(modifiedAt)

	if inc.Description != nil {
		create.SetDescription(*inc.Description)
	}
	if inc.EndDate != nil {
		create.SetEndDate(*inc.EndDate)
	}
	if inc.Status != "" {
		create.SetStatus(string(inc.Status))
	}
	if inc.CreatedBy != nil {
		create.SetCreatedBy(*inc.CreatedBy)
	}
	if inc.ContactEmail != nil {
		create.SetContactEmail(*inc.ContactEmail)
	}
	if inc.Version != nil {
		create.SetVersion(*inc.Version)
	}

	componentIDs := make([]int, 0, len(inc.Components))
	for i := range inc.Components {
		if inc.Components[i].ID != 0 {
			componentIDs = append(componentIDs, int(inc.Components[i].ID))
		}
	}
	if len(componentIDs) > 0 {
		create.AddComponentIDs(componentIDs...)
	}

	created, err := create.Save(ctx)
	if err != nil {
		return 0, err
	}

	inc.ID = uint(created.ID)
	inc.Version = intPtr(created.Version)

	for i := range inc.Statuses {
		if inc.Statuses[i].ID != 0 {
			continue
		}
		id, errStatus := insertIncidentStatus(ctx, c, &inc.Statuses[i], inc.ID)
		if errStatus != nil {
			return 0, errStatus
		}
		inc.Statuses[i].ID = uint(id)
		inc.Statuses[i].IncidentID = inc.ID
	}

	return inc.ID, nil
}

func (db *DB) SaveIncident(ctx context.Context, inc *Incident) (uint, error) {
	return db.SaveIncidentTx(ctx, nil, inc)
}

// ModifyIncidentTx applies a modification (with maintenance optimistic locking and
// new status inserts) using the provided transaction.
func (db *DB) ModifyIncidentTx(ctx context.Context, tx *Tx, inc *Incident) error {
	return db.modifyIncident(ctx, db.clientFor(tx), inc)
}

func (db *DB) ModifyIncident(ctx context.Context, inc *Incident) error {
	return db.execWithTx(ctx, nil, func(client *ent.Client, _ entsql.ExecQuerier) error {
		return db.modifyIncident(ctx, client, inc)
	})
}

func (db *DB) modifyIncident(ctx context.Context, c *ent.Client, inc *Incident) error {
	if inc.Version == nil {
		return errors.New("version is required for event modification")
	}

	expectedVersion := *inc.Version
	newVersion := expectedVersion + 1
	inc.Version = &newVersion

	now := time.Now().UTC()

	update := c.Incident.Update().Where(incident.IDEQ(int(inc.ID)))
	if inc.Type == event.TypeMaintenance {
		update.Where(incident.VersionEQ(expectedVersion))
	}
	applyIncidentPatch(update, inc)
	update.SetVersion(newVersion).SetModifiedAt(now)

	affected, err := update.Save(ctx)
	if err != nil {
		return err
	}
	if inc.Type == event.TypeMaintenance && affected == 0 {
		return ErrVersionConflict
	}

	for i := range inc.Statuses {
		if inc.Statuses[i].ID != 0 {
			continue
		}
		id, errStatus := insertIncidentStatus(ctx, c, &inc.Statuses[i], inc.ID)
		if errStatus != nil {
			return errStatus
		}
		inc.Statuses[i].ID = uint(id)
		inc.Statuses[i].IncidentID = inc.ID
	}

	return nil
}

// applyIncidentPatch sets the non-zero fields only, so nil pointers and empty
// scalars are left untouched, mirroring the previous ORM behaviour.
func applyIncidentPatch(update *ent.IncidentUpdate, inc *Incident) {
	if inc.Text != nil {
		update.SetText(*inc.Text)
	}
	if inc.Description != nil {
		update.SetDescription(*inc.Description)
	}
	if inc.StartDate != nil {
		update.SetStartDate(*inc.StartDate)
	}
	if inc.EndDate != nil {
		update.SetEndDate(*inc.EndDate)
	}
	if inc.Impact != nil {
		update.SetImpact(*inc.Impact)
	}
	if inc.Status != "" {
		update.SetStatus(string(inc.Status))
	}
	if inc.System {
		update.SetSystem(true)
	}
	if inc.Type != "" {
		update.SetType(incident.Type(inc.Type))
	}
	if inc.CreatedAt != nil {
		update.SetCreatedAt(*inc.CreatedAt)
	}
	if inc.CreatedBy != nil {
		update.SetCreatedBy(*inc.CreatedBy)
	}
	if inc.ContactEmail != nil {
		update.SetContactEmail(*inc.ContactEmail)
	}
}

// AddComponentToIncident adds a component and a status update to an incident using optimistic locking.
func (db *DB) AddComponentToIncident(ctx context.Context, inc *Incident, comp *Component, status IncidentStatus) error {
	return db.execWithTx(ctx, nil, func(client *ent.Client, _ entsql.ExecQuerier) error {
		return addComponentToIncident(ctx, client, inc, comp, status)
	})
}

// AddComponentToIncidentTx adds a component and a status update inside the
// caller's transaction, for callers that already hold a lock on the incident.
func (db *DB) AddComponentToIncidentTx(
	ctx context.Context, tx *Tx, inc *Incident, comp *Component, status IncidentStatus,
) error {
	return addComponentToIncident(ctx, db.clientFor(tx), inc, comp, status)
}

func addComponentToIncident(
	ctx context.Context, client *ent.Client, inc *Incident, comp *Component, status IncidentStatus,
) error {
	if inc.Version == nil {
		return errors.New("version is required for incident modification")
	}

	expectedVersion := *inc.Version
	newVersion := expectedVersion + 1

	affected, err := client.Incident.Update().
		Where(incident.IDEQ(int(inc.ID)), incident.VersionEQ(expectedVersion)).
		SetVersion(newVersion).
		Save(ctx)
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrVersionConflict
	}

	if comp.ID != 0 {
		if _, err = client.Incident.UpdateOneID(int(inc.ID)).AddComponentIDs(int(comp.ID)).Save(ctx); err != nil {
			return err
		}
		inc.Components = append(inc.Components, *comp)
	}

	if _, err = insertIncidentStatus(ctx, client, &status, inc.ID); err != nil {
		return err
	}

	inc.Version = &newVersion
	return nil
}

// ReOpenIncident the special function if you need to NULL your end_date.
func (db *DB) ReOpenIncident(ctx context.Context, inc *Incident) error {
	if inc.Version == nil {
		return errors.New("version is required for incident modification")
	}

	expectedVersion := *inc.Version
	newVersion := expectedVersion + 1

	affected, err := db.e.Incident.Update().
		Where(incident.IDEQ(int(inc.ID)), incident.VersionEQ(expectedVersion)).
		ClearEndDate().
		SetVersion(newVersion).
		Save(ctx)
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrVersionConflict
	}

	inc.Version = &newVersion
	return nil
}

// GetEventsByComponentID retrieves all public events associated with a specific component ID.
// Maintenance events in pending_review/reviewed status are excluded (require authentication).
// Not affected to getActiveEventsForComponent (v2.go) because IsActive filter already contains
// exceptions for "event.TypeMaintenance, event.MaintenancePendingReview, event.MaintenanceReviewed".
// Supports optional filtering parameters: isActive, Types, LastCount.
func (db *DB) GetEventsByComponentID(
	ctx context.Context, componentID uint, params ...*IncidentsParams,
) ([]*Incident, error) {
	var param IncidentsParams
	if params != nil && params[0] != nil {
		param = *params[0]
	}

	preds := []predicate.Incident{
		incident.HasComponentsWith(component.IDEQ(int(componentID))),
	}
	preds = append(preds, publicEventPredicates()...)

	if param.IsActive != nil && *param.IsActive {
		currentTime := time.Now().UTC()
		preds = append(preds, incident.Or(
			incident.EndDateIsNil(),
			incident.And(
				incident.StartDateLTE(currentTime),
				incident.EndDateGTE(currentTime),
				incident.StatusNotIn(
					string(event.IncidentResolved),
					string(event.MaintenanceCompleted),
					string(event.MaintenanceCancelled),
					string(event.InfoCompleted),
					string(event.InfoCancelled),
				),
			),
		))
	}

	if len(param.Types) > 0 {
		types := make([]incident.Type, 0, len(param.Types))
		for _, t := range param.Types {
			types = append(types, incident.Type(t))
		}
		preds = append(preds, incident.TypeIn(types...))
	}

	query := db.e.Incident.Query().
		Where(preds...).
		WithComponents(func(q *ent.ComponentQuery) {
			q.Select(component.FieldID, component.FieldName)
			q.WithAttributes()
		})

	if param.LastCount != 0 {
		query = query.Order(incident.ByID(entsql.OrderDesc())).Limit(param.LastCount)
	} else {
		query = query.Order(incident.ByID(entsql.OrderAsc()))
	}

	rows, err := query.All(ctx)
	if err != nil {
		return nil, err
	}

	incidents := make([]*Incident, 0, len(rows))
	for _, row := range rows {
		incidents = append(incidents, incidentFromEnt(row))
	}

	grouped, err := statusesByIncident(ctx, db.e, incidentIDs(rows))
	if err != nil {
		return nil, err
	}
	attachStatuses(incidents, grouped)

	return incidents, nil
}

func (db *DB) GetIncidentsByComponentAttr(
	ctx context.Context, attr *ComponentAttr, params ...*IncidentsParams,
) ([]*Incident, error) {
	// Get all public incidents for components with this attribute.
	// Maintenance events in pending_review/reviewed status are excluded (require authentication).
	var param IncidentsParams
	if params != nil && params[0] != nil {
		param = *params[0]
	}

	// The previous ORM joined the relation and the attribute tables directly, so an
	// incident matched by several components appeared once per match. The raw id
	// query keeps that shape and its ordering.
	query := incidentsByComponentAttrQuery
	args := []any{
		attr.Name, attr.Value,
		string(event.TypeMaintenance), string(event.MaintenancePendingReview), string(event.MaintenanceReviewed),
		string(event.TypeMaintenance), string(event.MaintenanceCancelled),
		string(event.MaintenancePlanned), string(event.MaintenanceInProgress),
		string(event.MaintenanceModified), string(event.MaintenanceCompleted),
	}
	if param.LastCount != 0 {
		query += " ORDER BY incident.id DESC LIMIT $12"
		args = append(args, param.LastCount)
	}

	ids, err := scanIntColumn(ctx, db.rawFor(nil), query, args...)
	if err != nil {
		return nil, err
	}

	return db.incidentsByIDs(ctx, ids)
}

func (db *DB) GetComponent(ctx context.Context, id int) (*Component, error) {
	e, err := db.e.Component.Query().
		Where(component.IDEQ(id)).
		WithAttributes().
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrDBComponentDSNotExist
		}
		return nil, err
	}

	comp := componentFromEnt(e)
	return &comp, nil
}

// GetIncidentComponents returns the components currently linked to the incident.
func (db *DB) GetIncidentComponents(ctx context.Context, incidentID int) ([]Component, error) {
	e, err := db.e.Incident.Query().
		Where(incident.IDEQ(incidentID)).
		WithComponents(func(q *ent.ComponentQuery) {
			q.Select(component.FieldID, component.FieldName)
		}).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrDBIncidentDSNotExist
		}
		return nil, err
	}

	components := make([]Component, 0, len(e.Edges.Components))
	for _, c := range e.Edges.Components {
		components = append(components, componentFromEnt(c))
	}

	return components, nil
}

func (db *DB) GetComponentsAsMap(ctx context.Context) (map[int]*Component, error) {
	rows, err := db.e.Component.Query().All(ctx)
	if err != nil {
		return nil, err
	}

	compMap := make(map[int]*Component, len(rows))
	for _, row := range rows {
		comp := componentFromEnt(row)
		compMap[int(comp.ID)] = &comp
	}

	return compMap, nil
}

func (db *DB) GetComponentsWithValues(ctx context.Context) ([]Component, error) {
	rows, err := db.e.Component.Query().
		WithAttributes().
		Order(component.ByID(entsql.OrderAsc())).
		All(ctx)
	if err != nil {
		return nil, err
	}

	components := make([]Component, 0, len(rows))
	for _, row := range rows {
		components = append(components, componentFromEnt(row))
	}

	return components, nil
}

// GetComponentFromNameAttrs returns the Component from its name and region attribute.
func (db *DB) GetComponentFromNameAttrs(ctx context.Context, name string, attr *ComponentAttr) (*Component, error) {
	e, err := db.e.Component.Query().
		Where(
			component.NameEQ(name),
			component.HasAttributesWith(componentattr.ValueEQ(attr.Value)),
		).
		WithAttributes().
		Order(component.ByID(entsql.OrderAsc())).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, ErrDBComponentDSNotExist
		}
		return nil, err
	}

	comp := componentFromEnt(e)
	return &comp, nil
}

func (db *DB) SaveComponent(ctx context.Context, comp *Component) (uint, error) {
	hasRegion := false
	region := ""
	for i := range comp.Attrs {
		if comp.Attrs[i].Name == regionAttrName {
			hasRegion = true
			region = comp.Attrs[i].Value
			break
		}
	}
	if !hasRegion {
		return 0, fmt.Errorf("missing required region attribute")
	}

	now := time.Now().UTC()
	if comp.CreatedAt == nil {
		comp.CreatedAt = &now
	}
	if comp.ModifiedAt == nil {
		comp.ModifiedAt = &now
	}

	var id uint
	err := db.execWithTx(ctx, nil, func(client *ent.Client, raw entsql.ExecQuerier) error {
		// The existence check and the insert must hold the same key, otherwise
		// concurrent callers can both pass the check and create a duplicate.
		if lockErr := lockComponentName(ctx, raw, comp.Name, region); lockErr != nil {
			return lockErr
		}

		exists, err := client.Component.Query().
			Where(
				component.NameEQ(comp.Name),
				component.HasAttributesWith(
					componentattr.NameEQ(regionAttrName),
					componentattr.ValueEQ(region),
				),
			).
			Exist(ctx)
		if err != nil {
			return err
		}
		if exists {
			return ErrDBComponentExists
		}

		created, err := client.Component.Create().
			SetName(comp.Name).
			SetCreatedAt(*comp.CreatedAt).
			SetModifiedAt(*comp.ModifiedAt).
			Save(ctx)
		if err != nil {
			return err
		}

		for i := range comp.Attrs {
			attr, attrErr := client.ComponentAttr.Create().
				SetName(comp.Attrs[i].Name).
				SetValue(comp.Attrs[i].Value).
				SetComponentID(created.ID).
				Save(ctx)
			if attrErr != nil {
				return attrErr
			}
			comp.Attrs[i].ID = uint(attr.ID)
			comp.Attrs[i].ComponentID = uint(created.ID)
		}

		id = uint(created.ID)
		return nil
	})
	if err != nil {
		return 0, err
	}

	comp.ID = id
	return id, nil
}

func (db *DB) MoveComponentFromOldToAnotherIncident(
	ctx context.Context, comp *Component, incOld, incNew *Incident, closeOld bool,
) (*Incident, error) {
	timeNow := time.Now().UTC()

	if comp.Name == "" {
		c, err := db.GetComponent(ctx, int(comp.ID))
		if err != nil {
			return nil, err
		}
		comp = c
	}

	incNew.Components = append(incNew.Components, *comp)
	text := fmt.Sprintf("%s moved from %s", comp.PrintAttrs(), incOld.Link())
	incNew.Statuses = append(incNew.Statuses, IncidentStatus{
		IncidentID: incNew.ID,
		Status:     event.OutDatedSystem,
		Text:       text,
		Timestamp:  timeNow,
	})

	text = fmt.Sprintf("%s moved to %s", comp.PrintAttrs(), incNew.Link())
	status := event.OutDatedSystem

	if closeOld {
		text = fmt.Sprintf("%s, Incident closed by system", text)
		status = event.IncidentResolved
		incOld.Status = event.IncidentResolved
	}

	incOld.Statuses = append(incOld.Statuses, IncidentStatus{
		IncidentID: incOld.ID,
		Status:     status,
		Text:       text,
		Timestamp:  timeNow,
	})
	if closeOld {
		incOld.EndDate = &timeNow
	}

	err := db.execWithTx(ctx, nil, func(client *ent.Client, _ entsql.ExecQuerier) error {
		if !closeOld && comp.ID != 0 {
			if errRemove := removeIncidentComponent(ctx, client, incOld.ID, comp.ID); errRemove != nil {
				return errRemove
			}
			dropIncidentComponent(incOld, comp.ID)
		}

		if errSave := saveIncidentFull(ctx, client, incNew); errSave != nil {
			return errSave
		}
		return saveIncidentFull(ctx, client, incOld)
	})
	if err != nil {
		return nil, err
	}

	return incNew, nil
}

// currentComponentsTx re-reads the components to extract inside the
// transaction, preserving the caller's order. A component that disappeared
// aborts the extraction instead of being reported with stale attributes.
func (db *DB) currentComponentsTx(ctx context.Context, tx *Tx, comps []Component) ([]Component, error) {
	ids := make([]int, 0, len(comps))
	for i := range comps {
		if comps[i].ID != 0 {
			ids = append(ids, int(comps[i].ID))
		}
	}
	if len(ids) == 0 {
		return comps, nil
	}

	rows, err := db.clientFor(tx).Component.Query().
		Where(component.IDIn(ids...), component.DeletedAtIsNil()).
		WithAttributes().
		All(ctx)
	if err != nil {
		return nil, err
	}

	byID := make(map[int]Component, len(rows))
	for _, row := range rows {
		byID[row.ID] = componentFromEnt(row)
	}

	out := make([]Component, len(comps))
	for i := range comps {
		if comps[i].ID == 0 {
			out[i] = comps[i]
			continue
		}
		stored, ok := byID[int(comps[i].ID)]
		if !ok {
			return nil, ErrDBComponentDSNotExist
		}
		out[i] = stored
	}

	return out, nil
}

func (db *DB) ExtractComponentsToNewIncident(
	ctx context.Context, comp []Component, incOld *Incident, impact int, text string, description *string,
) (*Incident, error) {
	if len(comp) == 0 {
		return nil, fmt.Errorf("no components to extract")
	}

	timeNow := time.Now().UTC()

	var inc *Incident

	err := db.WithTx(ctx, func(tx *Tx) error {
		// The caller loaded the source incident before this transaction, so lock
		// and re-read it: its components, statuses and version may have changed.
		if lockErr := lockIncidentRows(ctx, db.rawFor(tx), incOld.ID); lockErr != nil {
			return lockErr
		}
		freshOld, readErr := db.getIncidentTx(ctx, tx, int(incOld.ID))
		if readErr != nil {
			return readErr
		}
		*incOld = *freshOld

		freshComps, readErr := db.currentComponentsTx(ctx, tx, comp)
		if readErr != nil {
			return readErr
		}
		comp = freshComps

		// Extraction splits the source incident, it does not start a new outage:
		// the moved components keep the source interval. Only the moved from/to
		// statuses below are stamped with the extraction time.
		startDate := *incOld.StartDate
		var endDate *time.Time
		if incOld.EndDate != nil {
			end := *incOld.EndDate
			endDate = &end
		}

		inc = &Incident{
			Text:        &text,
			Description: description,
			StartDate:   &startDate,
			EndDate:     endDate,
			Impact:      &impact,
			Statuses:    []IncidentStatus{},
			Status:      event.OutDatedSystem,
			System:      false,
			Type:        event.TypeIncident,
			Components:  comp,
		}

		if _, saveErr := db.SaveIncidentTx(ctx, tx, inc); saveErr != nil {
			return saveErr
		}

		appendExtractionStatuses(inc, incOld, comp, timeNow)

		client := db.clientFor(tx)
		if errRemove := detachExtractedComponents(ctx, client, incOld, comp); errRemove != nil {
			return errRemove
		}

		if errSave := saveIncidentFull(ctx, client, inc); errSave != nil {
			return errSave
		}
		return saveIncidentFull(ctx, client, incOld)
	})
	if err != nil {
		return nil, err
	}

	return inc, nil
}

// appendExtractionStatuses records the move on both incidents; the following
// saveIncidentFull calls insert the rows.
func appendExtractionStatuses(inc, incOld *Incident, comp []Component, timeNow time.Time) {
	for _, c := range comp {
		inc.Statuses = append(inc.Statuses, IncidentStatus{
			IncidentID: inc.ID,
			Status:     event.OutDatedSystem,
			Text:       fmt.Sprintf("%s moved from %s", c.PrintAttrs(), incOld.Link()),
			Timestamp:  timeNow,
		})
	}

	for _, c := range comp {
		incOld.Statuses = append(incOld.Statuses, IncidentStatus{
			IncidentID: incOld.ID,
			Status:     event.OutDatedSystem,
			Text:       fmt.Sprintf("%s moved to %s", c.PrintAttrs(), inc.Link()),
			Timestamp:  timeNow,
		})
	}
}

// detachExtractedComponents removes the extracted components from the source
// incident and from its in-memory association list.
func detachExtractedComponents(
	ctx context.Context, client *ent.Client, incOld *Incident, comp []Component,
) error {
	for i := range comp {
		if comp[i].ID == 0 {
			continue
		}
		if err := removeIncidentComponent(ctx, client, incOld.ID, comp[i].ID); err != nil {
			return err
		}
		dropIncidentComponent(incOld, comp[i].ID)
	}

	return nil
}

func (db *DB) IncreaseIncidentImpact(ctx context.Context, inc *Incident, impact int) (*Incident, error) {
	if inc.Version == nil {
		return nil, errors.New("version is required for incident modification")
	}

	expectedVersion := *inc.Version
	newVersion := expectedVersion + 1

	timeNow := time.Now().UTC()
	text := recordImpactIncrease(inc, impact, timeNow)

	// Only non-zero fields are written for the incident row, mirroring the
	// previous struct-based update. incident_status has no Ent edge, so the
	// appended status row is inserted directly in the same transaction.
	tx, err := db.e.Tx(ctx)
	if err != nil {
		return nil, err
	}

	update := tx.Incident.Update().
		Where(incident.IDEQ(int(inc.ID)), incident.VersionEQ(expectedVersion))
	if inc.Text != nil && *inc.Text != "" {
		update.SetText(*inc.Text)
	}
	if inc.Description != nil {
		update.SetDescription(*inc.Description)
	}
	if inc.StartDate != nil {
		update.SetStartDate(*inc.StartDate)
	}
	if inc.EndDate != nil {
		update.SetEndDate(*inc.EndDate)
	}
	update.SetImpact(*inc.Impact)
	if inc.Status != "" {
		update.SetStatus(string(inc.Status))
	}
	if inc.System {
		update.SetSystem(true)
	}
	if inc.Type != "" {
		update.SetType(incident.Type(inc.Type))
	}
	if inc.CreatedAt != nil {
		update.SetCreatedAt(*inc.CreatedAt)
	}
	update.SetModifiedAt(timeNow)
	if inc.CreatedBy != nil {
		update.SetCreatedBy(*inc.CreatedBy)
	}
	if inc.ContactEmail != nil {
		update.SetContactEmail(*inc.ContactEmail)
	}
	update.SetVersion(newVersion)

	affected, err := update.Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if affected == 0 {
		_ = tx.Rollback()
		return nil, ErrVersionConflict
	}

	_, err = tx.IncidentStatus.Create().
		SetIncidentID(int(inc.ID)).
		SetStatus(string(event.OutDatedSystem)).
		SetText(text).
		SetTimestamp(timeNow).
		SetCreatedAt(timeNow).
		SetModifiedAt(timeNow).
		Save(ctx)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}

	if err = tx.Commit(); err != nil {
		return nil, err
	}

	inc.Version = &newVersion
	return inc, nil
}

// recordImpactIncrease appends the status for the impact change to the
// in-memory incident and returns its text.
func recordImpactIncrease(inc *Incident, impact int, timeNow time.Time) string {
	text := fmt.Sprintf("impact changed from %d to %d", *inc.Impact, impact)
	inc.Statuses = append(inc.Statuses, IncidentStatus{
		IncidentID: inc.ID,
		Status:     event.OutDatedSystem,
		Text:       text,
		Timestamp:  timeNow,
		CreatedAt:  &timeNow,
		ModifiedAt: &timeNow,
	})
	inc.Impact = &impact
	inc.ModifiedAt = &timeNow

	return text
}

func (db *DB) GetUniqueAttributeValues(ctx context.Context, attrName string) ([]string, error) {
	rows, err := db.e.ComponentAttr.Query().
		Where(componentattr.NameEQ(attrName)).
		Select(componentattr.FieldValue).
		Order(componentattr.ByValue(entsql.OrderAsc())).
		All(ctx)
	if err != nil {
		return nil, err
	}

	values := make([]string, 0, len(rows))
	for i, row := range rows {
		if i > 0 && rows[i-1].Value == row.Value {
			continue
		}
		values = append(values, row.Value)
	}

	return values, nil
}

func (db *DB) GetEventUpdates(ctx context.Context, incidentID uint) ([]IncidentStatus, error) {
	rows, err := db.e.IncidentStatus.Query().
		Where(incidentstatus.IncidentID(int(incidentID))).
		Order(incidentstatus.ByID(entsql.OrderAsc())).
		All(ctx)
	if err != nil {
		return nil, err
	}

	updates := make([]IncidentStatus, 0, len(rows))
	for _, row := range rows {
		updates = append(updates, incidentStatusFromEnt(row))
	}

	return updates, nil
}

// ModifyEventUpdateTx patches an event status update's text using the provided
// transaction and returns the updated row.
func (db *DB) ModifyEventUpdateTx(ctx context.Context, tx *Tx, update IncidentStatus) (IncidentStatus, error) {
	c := db.clientFor(tx)
	now := time.Now().UTC()

	affected, err := c.IncidentStatus.Update().
		Where(
			incidentstatus.IDEQ(int(update.ID)),
			incidentstatus.IncidentIDEQ(int(update.IncidentID)),
		).
		SetText(update.Text).
		SetModifiedAt(now).
		Save(ctx)
	if err != nil {
		return IncidentStatus{}, err
	}
	if affected == 0 {
		return IncidentStatus{}, ErrDBEventUpdateDSNotExist
	}

	row, err := c.IncidentStatus.Query().
		Where(incidentstatus.IDEQ(int(update.ID))).
		Only(ctx)
	if err != nil {
		return IncidentStatus{}, err
	}

	return incidentStatusFromEnt(row), nil
}

func (db *DB) ModifyEventUpdate(ctx context.Context, update IncidentStatus) (IncidentStatus, error) {
	return db.ModifyEventUpdateTx(ctx, nil, update)
}
