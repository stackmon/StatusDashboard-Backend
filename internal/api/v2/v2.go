package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	apiErrors "github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/api/rbac"
	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
	"github.com/stackmon/otc-status-dashboard/internal/notification"
)

const (
	defaultIncidentLimit = 50
	defaultPageNumber    = 1
	maxDescriptionLength = 1500
)

const (
	authorizedView = true
)

const (
	UserIDContextKey      = "userID"
	UserIDRolesContextKey = "userIDRoles"
	UserEmailContextKey   = "userEmail"
	RoleContextKey        = "role"
)

type IncidentID struct {
	// The value reaches PostgreSQL integer columns, so out-of-range IDs must be
	// rejected before the query instead of failing inside the database.
	ID int `json:"id" uri:"eventID" binding:"required,gte=0,lte=2147483647"`
}

type IncidentData struct {
	Title string `json:"title" binding:"required"`
	//TODO: this field only valid for incident creation (legacy), but it should be an additional field in DB.
	Description string `json:"description,omitempty"`
	//    INCIDENT_IMPACTS = {
	//        0: Impact(0, "maintenance", "Scheduled maintenance", "info"),
	//        1: Impact(1, "minor", "Minor incident (i.e. performance impact)"),
	//        2: Impact(2, "major", "Major incident"),
	//        3: Impact(3, "outage", "Service outage"),
	//    }
	Impact     *int  `json:"impact" binding:"required,gte=0,lte=3"`
	Components []int `json:"components" binding:"required"`
	// Datetime format is standard: "2006-01-01T12:00:00Z"
	StartDate    time.Time         `json:"start_date" binding:"required"`
	EndDate      *time.Time        `json:"end_date,omitempty"`
	System       *bool             `json:"system,omitempty"`
	Type         string            `json:"type" binding:"required,oneof=maintenance info incident"`
	Updates      []EventUpdateData `json:"updates,omitempty"`
	ContactEmail string            `json:"contact_email,omitempty"`
	CreatedBy    string            `json:"creator,omitempty"`
	Version      *int              `json:"version,omitempty"`
	// Status does not take into account OutDatedSystem status.
	Status event.Status `json:"status,omitempty"`
}

type Incident struct {
	IncidentID
	IncidentData
}

type APIGetIncidentsQuery struct {
	Types      *string       `form:"type" binding:"omitempty"` // custom validation in parseAndSetTypes
	IsActive   *bool         `form:"active" binding:"omitempty"`
	Status     *event.Status `form:"status"` // custom validation in validateAndSetStatus
	StartDate  *time.Time    `form:"start_date" binding:"omitempty"`
	EndDate    *time.Time    `form:"end_date" binding:"omitempty"`
	Impact     *int          `form:"impact" binding:"omitempty,gte=0,lte=3"`
	System     *bool         `form:"system" binding:"omitempty"`
	Components *string       `form:"components"` // custom validation in parseAndSetComponents
	Page       *int          `form:"page" binding:"omitempty,gte=1"`
	Limit      *int          `form:"limit"` // custom validation in validateAndSetLimit
}

func bindIncidentsQuery(c *gin.Context) (*APIGetIncidentsQuery, error) {
	var query APIGetIncidentsQuery

	if err := c.ShouldBindQuery(&query); err != nil {
		return nil, apiErrors.ErrIncidentFQueryInvalidFormat
	}

	if query.StartDate != nil && query.EndDate != nil && query.EndDate.Before(*query.StartDate) {
		return nil, apiErrors.ErrIncidentFQueryInvalidFormat
	}
	return &query, nil
}

func parseFilterParams(c *gin.Context) (*db.IncidentsParams, error) {
	query, err := bindIncidentsQuery(c)
	if err != nil {
		return nil, err
	}

	params := &db.IncidentsParams{
		StartDate: query.StartDate,
		EndDate:   query.EndDate,
		Impact:    query.Impact,
		IsSystem:  query.System,
	}

	if query.IsActive != nil {
		if !*query.IsActive {
			return nil, apiErrors.ErrIncidentFQueryInvalidFormat
		}
		params.IsActive = query.IsActive
	}

	// Status: Manual validation.
	// validateAndSetStatus there is in validation.go (package v2)
	err = validateAndSetStatus(query.Status, params)
	if err != nil {
		return nil, err
	}

	// parseAndSetComponents check components and set them to db params
	err = parseAndSetComponents(query.Components, params)
	if err != nil {
		return nil, err
	}

	// parseAndSetTypes check event types and set them to db params
	err = parseAndSetTypes(query.Types, params)
	if err != nil {
		return nil, err
	}

	return params, nil
}

func parsePaginationParams(c *gin.Context, params *db.IncidentsParams) error {
	query, err := bindIncidentsQuery(c)
	if err != nil {
		return err
	}

	err = validateAndSetLimit(query.Limit, params)
	if err != nil {
		return err
	}

	err = validateAndSetPage(query.Page, params)
	if err != nil {
		return err
	}

	limit := defaultIncidentLimit
	if params.Limit != nil {
		limit = *params.Limit
	}
	params.Limit = &limit
	return nil
}

// hasExtendedView checks if the caller holds a role that grants the extended
// view of internal event fields (creator, contact_email, version). Reporter
// roles are machine principals and stay on the public view.
func hasExtendedView(c *gin.Context, svc *rbac.Service) bool {
	if svc == nil {
		return false
	}

	val, exists := c.Get(UserIDRolesContextKey)
	if !exists {
		return false
	}

	roles, ok := val.([]string)
	if !ok || len(roles) == 0 {
		return false
	}

	return svc.ResolveRole(roles).CanViewInternalFields()
}

func GetIncidentsHandler(dbInst *db.DB, logger *zap.Logger, svc *rbac.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve and parse incidents params from query")
		params, err := parseFilterParams(c)
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		isAuth := hasExtendedView(c, svc)

		logger.Debug("retrieve incidents with params", zap.Any("params", params))
		r, err := dbInst.GetEvents(c.Request.Context(), isAuth, params)
		if err != nil {
			logger.Error("failed to retrieve incidents", zap.Error(err))
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		if len(r) == 0 {
			logger.Debug("no incidents found matching the specific criteria", zap.Any("params", params))
			c.JSON(http.StatusOK, gin.H{"data": []Incident{}})
			return
		}

		incidents := make([]*Incident, len(r))
		for i, inc := range r {
			incidents[i] = toAPIEvent(inc, isAuth)
		}

		c.JSON(http.StatusOK, gin.H{"data": incidents})
	}
}

func GetEventsHandler(dbInst *db.DB, logger *zap.Logger, svc *rbac.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve and parse events params from query")
		params, err := parseFilterParams(c)
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}
		err = parsePaginationParams(c, params)
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		isAuth := hasExtendedView(c, svc)

		logger.Debug("retrieve events with params", zap.Any("params", params))
		r, total, err := dbInst.GetEventsWithCount(c.Request.Context(), isAuth, params)
		if err != nil {
			logger.Error("failed to retrieve incidents", zap.Error(err))
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		if total == 0 {
			logger.Debug(
				"no incidents found matching the specific criteria",
				zap.Any("params", params),
			)
			c.JSON(http.StatusOK, gin.H{"data": []Incident{}})
			return
		}

		events := make([]*Incident, len(r))
		for i, inc := range r {
			events[i] = toAPIEvent(inc, isAuth)
		}

		page := 1
		if params.Page != nil {
			page = *params.Page
		}

		limit := defaultIncidentLimit
		if params.Limit != nil {
			limit = *params.Limit
		}

		recordsPerPage := limit
		totalPages := 1
		if limit == 0 {
			recordsPerPage = int(total)
			page = 1
		} else if total > 0 {
			totalPages = int((total + int64(limit) - 1) / int64(limit))
		}

		c.JSON(http.StatusOK, gin.H{
			"data": events,
			"pagination": gin.H{
				"pageIndex":      page,
				"recordsPerPage": recordsPerPage,
				"totalRecords":   total,
				"totalPages":     totalPages,
			},
		})
	}
}

func GetIncidentHandler(dbInst *db.DB, logger *zap.Logger, svc *rbac.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve incident")
		var incID IncidentID
		if err := c.ShouldBindUri(&incID); err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		r, err := dbInst.GetIncident(c.Request.Context(), incID.ID)
		if err != nil {
			if errors.Is(err, db.ErrDBIncidentDSNotExist) {
				apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrIncidentDSNotExist)
				return
			}
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		isAuth := hasExtendedView(c, svc)
		// Hide pending_review and reviewed maintenance from non-authenticated users
		if !isAuth && r.Type == event.TypeMaintenance &&
			(r.Status == event.MaintenancePendingReview || r.Status == event.MaintenanceReviewed) {
			apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrIncidentDSNotExist)
			return
		}

		// Hide cancelled events that never reached a public active status
		if !isAuth && isCancelledWithoutPublicStatus(r) {
			apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrIncidentDSNotExist)
			return
		}

		c.JSON(http.StatusOK, toAPIEvent(r, isAuth))
	}
}

func toAPIEvent(inc *db.Incident, isAuth bool) *Incident {
	components := make([]int, len(inc.Components))
	for i, comp := range inc.Components {
		components[i] = int(comp.ID)
	}

	updates, latestDescription := mapEventUpdates(inc.Statuses, isAuth, inc.Status, inc.EndDate, inc.Type)

	var description string
	if latestDescription != "" {
		description = latestDescription
	} else if inc.Description != nil {
		description = *inc.Description
	}

	incData := IncidentData{
		Title:       *inc.Text,
		Description: description,
		Impact:      inc.Impact,
		Components:  components,
		StartDate:   *inc.StartDate,
		EndDate:     inc.EndDate,
		System:      &inc.System,
		Updates:     updates,
		Status:      eventStatus(inc),
		Type:        inc.Type,
	}

	if isAuth {
		if inc.ContactEmail != nil {
			incData.ContactEmail = *inc.ContactEmail
		}
		if inc.CreatedBy != nil {
			incData.CreatedBy = *inc.CreatedBy
		}
		// Version field is part of the maintenance optimistic-locking contract;
		// it is not meaningful (and should not be leaked) for other event types.
		if inc.Type == event.TypeMaintenance {
			incData.Version = inc.Version
		}
	}

	return &Incident{IncidentID{ID: int(inc.ID)}, incData}
}

func PostIncidentHandler(dbInst *db.DB, logger *zap.Logger, pub ...*notification.Publisher) gin.HandlerFunc {
	publisher := optionalPublisher(pub)
	return func(c *gin.Context) {
		var incData IncidentData
		if err := c.ShouldBindBodyWithJSON(&incData); err != nil {
			logger.Warn("incident creation failed: invalid request body", zap.Error(err))
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		if !prepareIncidentCreate(c, logger, &incData, publisher) {
			logger.Warn("incident creation failed: validation or authorization error")
			return
		}

		log := logger.With(zap.Any("incidentData", incData))
		log.Info("start to prepare for an incident creation")

		if incData.System == nil {
			var system bool
			incData.System = &system
		}

		result, err := routeIncidentCreation(c, dbInst, log, incData, publisher)
		if err != nil {
			if errors.Is(err, apiErrors.ErrIncidentSystemCreationWrongType) {
				logger.Warn("incident creation failed: invalid system incident type", zap.Error(err))
				apiErrors.RaiseBadRequestErr(c, err)
				return
			}
			if errors.Is(err, db.ErrVersionConflict) {
				logger.Warn("incident creation failed: version conflict", zap.Error(err))
				apiErrors.RaiseConflictErr(c, apiErrors.ErrVersionConflict)
				return
			}
			logger.Error("incident creation failed: internal error", zap.Error(err))
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		status := http.StatusOK
		for _, r := range result {
			if r.Error == apiErrors.ErrIncidentCreationMaintenanceExists.Error() {
				status = http.StatusConflict
				break
			}
		}
		c.JSON(status, PostIncidentResp{Result: result})
	}
}

func routeIncidentCreation(
	c *gin.Context, dbInst *db.DB, log *zap.Logger, incData IncidentData, pub *notification.Publisher,
) ([]*ProcessComponentResp, error) {
	ctx := c.Request.Context()
	if *incData.System {
		log.Info("system incident detected, using system incident creation logic")
		return handleSystemIncidentCreation(ctx, dbInst, log, incData, pub)
	}
	log.Info("regular incident detected, using regular incident creation logic")
	userID := getUserIDFromContext(c)
	return handleRegularIncidentCreation(ctx, dbInst, log, incData, userID, pub)
}

func handleSystemIncidentCreation(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, incData IncidentData, _ *notification.Publisher,
) ([]*ProcessComponentResp, error) {
	if incData.Type != event.TypeIncident {
		log.Info("system incident must be of type 'incident'")
		return nil, apiErrors.ErrIncidentSystemCreationWrongType
	}

	if incData.Description == "" {
		incData.Description = "System-wide incident affecting multiple components. Created automatically."
	}

	components, err := fetchComponents(ctx, dbInst, incData.Components)
	if err != nil {
		return nil, err
	}

	result := make([]*ProcessComponentResp, 0, len(components))
	for _, comp := range components {
		compResult, errProc := processSystemIncidentComponent(ctx, dbInst, log, comp, incData)
		if errProc != nil {
			return nil, errProc
		}
		result = append(result, compResult)
	}

	return result, nil
}

func fetchComponents(ctx context.Context, dbInst *db.DB, componentIDs []int) ([]db.Component, error) {
	components := make([]db.Component, len(componentIDs))
	for i, compID := range componentIDs {
		component, err := dbInst.GetComponent(ctx, compID)
		if err != nil {
			return nil, err
		}
		components[i] = *component
	}
	return components, nil
}

func processSystemIncidentComponent(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp db.Component, incData IncidentData,
) (*ProcessComponentResp, error) {
	log.Info("start to process component", zap.Any("component", comp))
	log.Info("find events with target component", zap.Uint("componentID", comp.ID))

	events, err := getActiveEventsForComponent(ctx, dbInst, comp.ID)
	if err != nil {
		return nil, err
	}
	log.Info("found events for component", zap.Uint("componentID", comp.ID), zap.Int("eventsCount", len(events)))

	if len(events) == 0 {
		return handleComponentWithNoEvents(ctx, dbInst, log, &comp, incData)
	}

	return handleComponentWithExistingEvents(ctx, dbInst, log, &comp, incData, events)
}

func getActiveEventsForComponent(ctx context.Context, dbInst *db.DB, componentID uint) ([]*db.Incident, error) {
	active := true
	params := &db.IncidentsParams{
		IsActive: &active,
		Types:    []string{event.TypeIncident, event.TypeMaintenance},
	}
	return dbInst.GetEventsByComponentID(ctx, componentID, params)
}

func handleComponentWithNoEvents(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp *db.Component, incData IncidentData,
) (*ProcessComponentResp, error) {
	log.Info("no events found for component, check and process all system incidents", zap.Uint("componentID", comp.ID))
	sysInc, err := addComponentToSystemIncident(ctx, dbInst, log, comp, incData)
	if err != nil {
		return nil, err
	}
	log.Info(
		"component added to system incident",
		zap.Uint("componentID", comp.ID), zap.Uint("incidentID", sysInc.ID),
	)
	return &ProcessComponentResp{
		ComponentID: int(comp.ID),
		IncidentID:  int(sysInc.ID),
	}, nil
}

func handleComponentWithExistingEvents(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp *db.Component, incData IncidentData, events []*db.Incident,
) (*ProcessComponentResp, error) {
	log.Info("checking events for the component", zap.Uint("componentID", comp.ID), zap.Int("eventsCount", len(events)))

	// Process events to find maintenance, non-system incidents, or system incidents
	// Priority: maintenance (highest) > non-system > system (lowest)
	var firstSystemIncident *db.Incident

	for _, evnt := range events {
		// Check for maintenance event - highest priority, return immediately
		if evnt.Type == event.TypeMaintenance {
			log.Info("we have maintenance event for the component, skip creation", zap.Uint("eventID", evnt.ID))
			return &ProcessComponentResp{
				ComponentID: int(comp.ID),
				IncidentID:  int(evnt.ID),
				Error:       apiErrors.ErrIncidentCreationMaintenanceExists.Error(),
			}, nil
		}

		// Check for non-system incident - second priority, return immediately
		if !evnt.System {
			log.Info(
				"found non-system incident for the component, return it",
				zap.Uint("componentID", comp.ID), zap.Uint("incidentID", evnt.ID),
			)
			return &ProcessComponentResp{
				ComponentID: int(comp.ID),
				IncidentID:  int(evnt.ID),
			}, nil
		}

		// Track the first system incident (lowest priority)
		if evnt.System && firstSystemIncident == nil {
			firstSystemIncident = evnt
		}
	}

	// If we found a system incident, handle it
	if firstSystemIncident != nil {
		return handleSystemIncidentWithImpactComparison(ctx, dbInst, log, comp, incData, firstSystemIncident)
	}

	// This should not be reached - if we have events, one of the conditions above should handle it
	log.Error("unexpected: no events matched any condition", zap.Uint("componentID", comp.ID))
	return nil, fmt.Errorf("no matching event condition for component %d", comp.ID)
}

func handleSystemIncidentWithImpactComparison(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp *db.Component, incData IncidentData, evnt *db.Incident,
) (*ProcessComponentResp, error) {
	log.Info(
		"found system incident for the component, compare impact",
		zap.Uint("componentID", comp.ID), zap.Uint("incidentID", evnt.ID),
	)

	if *evnt.Impact >= *incData.Impact {
		log.Info(
			"existing system incident has equal or higher impact, return the existed incident",
			zap.Uint("componentID", comp.ID), zap.Uint("incidentID", evnt.ID),
		)
		return &ProcessComponentResp{
			ComponentID: int(comp.ID),
			IncidentID:  int(evnt.ID),
		}, nil
	}

	// existing system incident has lower impact, move component to new system incident
	log.Info(
		"found system incident has lower impact, move component to the system incident with the target impact",
		zap.Uint("componentID", comp.ID), zap.Uint("fromIncidentID", evnt.ID),
	)

	sysInc, err := moveComponentFromToSystemIncidents(ctx, dbInst, log, comp, incData, evnt)
	if err != nil {
		return nil, err
	}
	log.Info(
		"component added to system incident",
		zap.Uint("componentID", comp.ID), zap.Uint("incidentID", sysInc.ID),
	)
	return &ProcessComponentResp{
		ComponentID: int(comp.ID),
		IncidentID:  int(sysInc.ID),
	}, nil
}

func addComponentToSystemIncident(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp *db.Component, incData IncidentData,
) (*db.Incident, error) {
	system := true
	active := true

	params := &db.IncidentsParams{
		Types:    []string{event.TypeIncident},
		IsSystem: &system,
		IsActive: &active,
	}

	var result *db.Incident
	err := dbInst.WithSystemIncidentLock(ctx, *incData.Impact, func(tx *db.Tx) error {
		// Re-query after taking the lock: a competing caller may have created
		// the system incident for this impact and committed it already.
		sysIncidents, errEvents := dbInst.GetEventsInternalTx(ctx, tx, params)
		if errEvents != nil {
			return errEvents
		}

		log.Info("found all system incidents", zap.Int("systemIncidentsCount", len(sysIncidents)))
		// check if we have any system incident with the target impact
		for _, sysInc := range sysIncidents {
			if sysInc.Impact == nil || *sysInc.Impact != *incData.Impact {
				continue
			}

			log.Info(
				"found existing system incident with target impact, link component to it",
				zap.Uint("componentID", comp.ID), zap.Uint("incidentID", sysInc.ID),
			)

			status := db.IncidentStatus{
				IncidentID: sysInc.ID,
				Status:     sysInc.Status,
				Text:       fmt.Sprintf("%s added to the incident by system.", comp.PrintAttrs()),
				Timestamp:  time.Now().UTC(),
			}
			if err := dbInst.AddComponentToIncidentTx(ctx, tx, sysInc, comp, status); err != nil {
				return err
			}
			result = sysInc
			return nil
		}

		log.Info(
			"no system incident found with the target impact",
			zap.Uint("componentID", comp.ID), zap.Int("impact", *incData.Impact),
		)
		log.Info("creating general system incident with target impact", zap.Int("impact", *incData.Impact))

		incIn := db.Incident{
			Text:        &incData.Title,
			Description: &incData.Description,
			StartDate:   &incData.StartDate,
			EndDate:     incData.EndDate,
			Impact:      incData.Impact,
			System:      *incData.System,
			Type:        incData.Type,
			Components:  []db.Component{*comp},
		}
		if err := createEventTx(ctx, dbInst, log, tx, &incIn, nil, nil); err != nil {
			return err
		}
		result = &incIn
		return nil
	})
	if err != nil {
		return nil, err
	}

	return result, nil
}

func moveComponentFromToSystemIncidents(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, comp *db.Component, incData IncidentData, oldInc *db.Incident,
) (*db.Incident, error) {
	system := true
	active := true

	params := &db.IncidentsParams{
		Types:    []string{event.TypeIncident},
		IsSystem: &system,
		IsActive: &active,
	}
	sysIncidents, errEvents := dbInst.GetEventsInternal(ctx, params)
	if errEvents != nil {
		return nil, errEvents
	}

	log.Info("found all system incidents", zap.Int("systemIncidentsCount", len(sysIncidents)))
	// check if we have any system incident with the target impact
	for _, sysInc := range sysIncidents {
		if sysInc.Impact != nil && *sysInc.Impact == *incData.Impact {
			log.Info(
				"found existing system incident with target impact, move component to it",
				zap.Uint("componentID", comp.ID), zap.Uint("incidentID", sysInc.ID),
			)

			closeOld := len(oldInc.Components) == 1

			inc, err := dbInst.MoveComponentFromOldToAnotherIncident(ctx, comp, oldInc, sysInc, closeOld)
			if err != nil {
				return nil, err
			}
			return inc, nil
		}
	}

	log.Info(
		"no system incident found with the target impact",
		zap.Uint("componentID", comp.ID), zap.Int("impact", *incData.Impact),
	)

	if len(oldInc.Components) == 1 {
		log.Info(
			"the source incident has only 1 target component with the lower impact, we can just update its impact",
			zap.Uint("componentID", comp.ID), zap.Uint("incidentID", oldInc.ID),
		)
		inc, err := dbInst.IncreaseIncidentImpact(ctx, oldInc, *incData.Impact)
		if err != nil {
			return nil, err
		}
		return inc, nil
	}

	log.Info(
		"the system incident has more components, "+
			"extract the target component to the new system incident with the target impact",
		zap.Int("impact", *incData.Impact),
	)

	inc, err := dbInst.ExtractComponentsToNewIncident(
		ctx,
		[]db.Component{*comp},
		oldInc,
		*incData.Impact,
		incData.Title,
		&incData.Description,
	)
	if err != nil {
		return nil, err
	}

	// Update the new incident to mark it as a system incident
	inc.System = true
	if err = dbInst.ModifyIncident(ctx, inc); err != nil {
		return nil, err
	}

	return inc, nil
}

func handleRegularIncidentCreation(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, incData IncidentData, userID *string, pub *notification.Publisher,
) ([]*ProcessComponentResp, error) {
	components := make([]db.Component, len(incData.Components))
	for i, comp := range incData.Components {
		components[i] = db.Component{ID: uint(comp)}
	}

	var contactEmail *string
	if incData.ContactEmail != "" {
		contactEmail = &incData.ContactEmail
	}

	incIn := db.Incident{
		Text:         &incData.Title,
		Description:  &incData.Description,
		StartDate:    &incData.StartDate,
		EndDate:      incData.EndDate,
		Impact:       incData.Impact,
		System:       *incData.System,
		Type:         incData.Type,
		Components:   components,
		CreatedBy:    userID,
		ContactEmail: contactEmail,
	}
	if incData.Status != "" {
		incIn.Status = incData.Status
	}

	log.Info("get active events from the database")
	isActive := true
	openedIncidents, err := dbInst.GetEventsInternal(ctx, &db.IncidentsParams{IsActive: &isActive})
	if err != nil {
		return nil, err
	}

	log.Info("opened incidents and maintenances retrieved", zap.Any("openedIncidents", openedIncidents))

	if err = createEvent(ctx, dbInst, log, &incIn, userID, pub); err != nil {
		return nil, err
	}

	// Handle simple cases where no component movement is needed
	if shouldSkipComponentMovement(openedIncidents, incData) {
		return createSimpleIncidentResult(log, &incIn, incData), nil
	}

	// Process component movement for complex cases
	return processComponentMovement(ctx, dbInst, log, &incIn, openedIncidents)
}

func shouldSkipComponentMovement(openedIncidents []*db.Incident, incData IncidentData) bool {
	return len(openedIncidents) == 0 || *incData.Impact == 0 || incData.Type == event.TypeInformation
}

func createSimpleIncidentResult(log *zap.Logger, incIn *db.Incident, incData IncidentData) []*ProcessComponentResp {
	if *incData.Impact == 0 {
		log.Info("the event is maintenance or info, finish the incident creation")
	} else {
		log.Info("no opened incidents, finish the incident creation")
	}

	result := make([]*ProcessComponentResp, 0, len(incIn.Components))
	for _, comp := range incIn.Components {
		result = append(result, &ProcessComponentResp{
			ComponentID: int(comp.ID),
			IncidentID:  int(incIn.ID),
		})
	}
	return result
}

func processComponentMovement(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, incIn *db.Incident, openedIncidents []*db.Incident,
) ([]*ProcessComponentResp, error) {
	log.Info("start to analyse component movement")
	result := make([]*ProcessComponentResp, 0, len(incIn.Components))

	for _, comp := range incIn.Components {
		compResult, err := processComponentInOpenedIncidents(ctx, dbInst, log, &comp, incIn, openedIncidents)
		if err != nil {
			return nil, err
		}
		result = append(result, compResult)
	}

	return result, nil
}

// processComponentInOpenedIncidents processes a single component against all opened incidents.
func processComponentInOpenedIncidents(
	ctx context.Context, dbInst *db.DB, log *zap.Logger,
	comp *db.Component, incIn *db.Incident, openedIncidents []*db.Incident,
) (*ProcessComponentResp, error) {
	compResult := &ProcessComponentResp{
		ComponentID: int(comp.ID),
	}

	for _, inc := range openedIncidents {
		if shouldSkipIncident(inc) {
			log.Info(
				"skip the component movement for maintenance or info incident",
				zap.Any("componentID", comp.ID), zap.Any("incident_opened", inc),
			)
			continue
		}

		moved, err := tryMoveComponentIfFound(ctx, dbInst, log, comp, inc, incIn, compResult)
		if err != nil {
			return nil, err
		}
		if moved {
			break
		}
	}

	if compResult.IncidentID == 0 {
		log.Info("there are no any opened incidents for given component, return created incident")
		compResult.IncidentID = int(incIn.ID)
	}

	return compResult, nil
}

// shouldSkipIncident determines if an incident should be skipped for component movement.
func shouldSkipIncident(inc *db.Incident) bool {
	return inc.Type == event.TypeInformation || inc.Type == event.TypeMaintenance
}

// incidentStore is the subset of the database facade needed to move a
// component between incidents; tests replace it with a stub.
type incidentStore interface {
	GetIncidentComponents(ctx context.Context, incidentID int) ([]db.Component, error)
	MoveComponentFromOldToAnotherIncident(
		ctx context.Context, comp *db.Component, incOld, incNew *db.Incident, closeOld bool,
	) (*db.Incident, error)
}

// tryMoveComponentIfFound attempts to move a component if it's found in the given incident.
func tryMoveComponentIfFound(
	ctx context.Context,
	dbInst *db.DB,
	log *zap.Logger,
	comp *db.Component,
	inc *db.Incident,
	incIn *db.Incident,
	compResult *ProcessComponentResp,
) (bool, error) {
	return moveComponentIfFound(ctx, dbInst, log, comp, inc, incIn, compResult)
}

func moveComponentIfFound(
	ctx context.Context,
	store incidentStore,
	log *zap.Logger,
	comp *db.Component,
	inc *db.Incident,
	incIn *db.Incident,
	compResult *ProcessComponentResp,
) (bool, error) {
	for _, incComp := range inc.Components {
		if comp.ID == incComp.ID {
			log.Info("found the component in the opened incident", zap.Any("component", comp), zap.Any("incident", inc))

			// inc.Components is the snapshot fetched before this request created
			// its incident; reload so the close decision reflects the current
			// component list.
			components, err := store.GetIncidentComponents(ctx, int(inc.ID))
			if err != nil {
				return false, err
			}

			closeInc := len(components) == 1
			incident, err := store.MoveComponentFromOldToAnotherIncident(ctx, comp, inc, incIn, closeInc)
			if err != nil {
				return false, err
			}
			compResult.IncidentID = int(incident.ID)
			return true, nil
		}
	}
	return false, nil
}

type PostIncidentResp struct {
	Result []*ProcessComponentResp `json:"result"`
}

type ProcessComponentResp struct {
	ComponentID int    `json:"component_id"`
	IncidentID  int    `json:"incident_id,omitempty"`
	Error       string `json:"error,omitempty"`
}

func validateEventCreation(incData IncidentData) error {
	if err := ValidateEventComponents(incData.Components); err != nil {
		return err
	}

	if err := validateEventDescription(incData); err != nil {
		return err
	}

	if err := validateEventCreationImpact(incData); err != nil {
		return err
	}

	if err := validateEventCreationTimes(incData); err != nil {
		return err
	}

	if len(incData.Updates) != 0 {
		return apiErrors.ErrIncidentUpdatesShouldBeEmpty
	}

	return nil
}

func validateEventDescription(incData IncidentData) error {
	if utf8.RuneCountInString(incData.Description) > maxDescriptionLength {
		return apiErrors.ErrIncidentDescriptionTooLong
	}

	return nil
}

func validateEventCreationImpact(incData IncidentData) error {
	if (incData.Type == event.TypeMaintenance || incData.Type == event.TypeInformation) && *incData.Impact != 0 {
		return apiErrors.ErrIncidentTypeImpactMismatch
	}

	if incData.Type == event.TypeIncident && *incData.Impact == 0 {
		return apiErrors.ErrIncidentTypeImpactMismatch
	}

	return nil
}

func validateEventCreationTimes(incData IncidentData) error {
	// you can't create an incident with the end_date
	if incData.Type == event.TypeIncident && incData.EndDate != nil {
		return apiErrors.ErrIncidentEndDateShouldBeEmpty
	}

	// you can't create an incident in the future
	if incData.Type == event.TypeIncident && incData.StartDate.After(time.Now().UTC()) {
		return apiErrors.ErrIncidentStartDateInFuture
	}

	if incData.Type == event.TypeMaintenance && incData.EndDate == nil {
		return apiErrors.ErrMaintenanceEndDateEmpty
	}

	return nil
}

func createEvent(
	ctx context.Context, dbInst *db.DB, log *zap.Logger,
	inc *db.Incident, userID *string, pub *notification.Publisher,
) error {
	log.Info("start to save an event to the database")

	err := dbInst.WithTx(ctx, func(tx *db.Tx) error {
		return createEventTx(ctx, dbInst, log, tx, inc, userID, pub)
	})
	if err == nil && inc.Type == event.TypeMaintenance {
		pub.Notify() // wake the worker after the commit
	}
	return err
}

// createEventTx saves an event and its initial status inside tx so callers can
// keep a read-check-write sequence in one transaction.
func createEventTx(
	ctx context.Context, dbInst *db.DB, log *zap.Logger, tx *db.Tx,
	inc *db.Incident, userID *string, pub *notification.Publisher,
) error {
	id, err := dbInst.SaveIncidentTx(ctx, tx, inc)
	if err != nil {
		return err
	}

	inc.ID = id

	log.Info("add initial status to the event", zap.Uint("eventID", inc.ID))
	var statusText string
	var status event.Status
	timestamp := time.Now().UTC()
	// Sometimes we have a gap between the start date and the current time.
	// Example: the incident was created now, but we add an update with a detected status since 1-2 seconds.
	// And on the FE it looks like the incident was created in the past.
	// it doesn't affect planned events, like maintenance or info, because they have a start date in the future.
	// However, if someone creates an incident with a start date in the past,
	// we should set up the right timestamp for the status update.
	if inc.StartDate.Before(timestamp) {
		timestamp = *inc.StartDate
	}

	switch inc.Type {
	case event.TypeInformation:
		statusText = event.InfoPlannedStatusText()
		status = event.InfoPlanned
	case event.TypeMaintenance:
		if inc.Status == event.MaintenancePendingReview {
			statusText = event.MaintenancePendingReviewStatusText()
			status = event.MaintenancePendingReview
		} else {
			statusText = event.MaintenancePlannedStatusText()
			status = event.MaintenancePlanned
		}
	case event.TypeIncident:
		statusText = event.IncidentDetectedStatusText()
		status = event.IncidentDetected
	}

	inc.Statuses = append(inc.Statuses, db.IncidentStatus{
		IncidentID: inc.ID,
		Status:     status,
		Text:       statusText,
		Timestamp:  timestamp,
		CreatedBy:  userID,
	})
	inc.Status = status

	if err = dbInst.ModifyIncidentTx(ctx, tx, inc); err != nil {
		return err
	}

	// A newly created maintenance has no previous status.
	return publishMaintenanceChange(ctx, tx, pub, inc, "", userID)
}

// optionalPublisher extracts the single optional publisher from a variadic arg.
func optionalPublisher(pub []*notification.Publisher) *notification.Publisher {
	if len(pub) > 0 {
		return pub[0]
	}
	return nil
}

// publishMaintenanceChange enqueues notification rows for a committed maintenance
// change inside tx. It is a no-op for non-maintenance events or a disabled publisher.
func publishMaintenanceChange(
	ctx context.Context, tx *db.Tx, pub *notification.Publisher,
	inc *db.Incident, oldStatus event.Status, userID *string,
) error {
	if !pub.Enabled() || inc.Type != event.TypeMaintenance {
		return nil
	}
	return pub.PublishTx(ctx, tx, notification.Change{
		IncidentID:   inc.ID,
		Title:        strDeref(inc.Text),
		OldStatus:    oldStatus,
		NewStatus:    inc.Status,
		ContactEmail: strDeref(inc.ContactEmail),
		Actor:        strDeref(userID),
	})
}

// strDeref returns the pointed-to string, or "" for a nil pointer.
func strDeref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// persistIncidentPatch writes the modification and its notification in one
// transaction, mapping failures to HTTP responses. It returns false when the
// caller should stop (an error response was already written). A notification is
// only enqueued on a real status transition, so no-op patches do not re-notify.
func persistIncidentPatch(
	c *gin.Context, dbInst *db.DB, logger *zap.Logger, publisher *notification.Publisher,
	storedIncident *db.Incident, oldStatus event.Status, userID *string,
) bool {
	statusChanged := storedIncident.Status != oldStatus
	err := dbInst.WithTx(c.Request.Context(), func(tx *db.Tx) error {
		if e := dbInst.ModifyIncidentTx(c.Request.Context(), tx, storedIncident); e != nil {
			return e
		}
		if !statusChanged {
			return nil
		}
		return publishMaintenanceChange(c.Request.Context(), tx, publisher, storedIncident, oldStatus, userID)
	})
	if err != nil {
		if errors.Is(err, db.ErrVersionConflict) {
			logger.Warn("incident patch failed: version conflict",
				zap.Uint("event_id", storedIncident.ID))
			apiErrors.RaiseConflictErr(c, apiErrors.ErrVersionConflict)
			return false
		}
		logger.Error("incident patch failed: database error",
			zap.Uint("event_id", storedIncident.ID), zap.Error(err))
		apiErrors.RaiseInternalErr(c, err)
		return false
	}

	if statusChanged && storedIncident.Type == event.TypeMaintenance {
		publisher.Notify() // wake the worker after the commit
	}
	return true
}

type PatchIncidentData struct {
	Title       *string      `json:"title,omitempty"`
	Description *string      `json:"description,omitempty"`
	Impact      *int         `json:"impact,omitempty"`
	Message     string       `json:"message" binding:"required"`
	Status      event.Status `json:"status" binding:"required"`
	UpdateDate  time.Time    `json:"update_date" binding:"required"`
	StartDate   *time.Time   `json:"start_date,omitempty"`
	EndDate     *time.Time   `json:"end_date,omitempty"`
	Type        string       `json:"type,omitempty" binding:"omitempty,oneof=maintenance info incident"`
	Version     *int         `json:"version"`
}

func PatchIncidentHandler(dbInst *db.DB, logger *zap.Logger, pub ...*notification.Publisher) gin.HandlerFunc {
	publisher := optionalPublisher(pub)
	return func(c *gin.Context) {
		logger.Debug("update incident")

		storedIncident, ok := getEventFromContext(c)
		if !ok {
			logger.Error("event not found or invalid type in context")
			apiErrors.RaiseInternalErr(c, errors.New("internal context error"))
			return
		}

		// Capture the pre-change status before any mutation for the notification summary.
		oldStatus := storedIncident.Status

		var incData PatchIncidentData
		if err := c.ShouldBindBodyWithJSON(&incData); err != nil {
			logger.Warn("incident patch failed: invalid request body", zap.Error(err))
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		if storedIncident.Type == event.TypeMaintenance && incData.Version == nil {
			logger.Info("incident patch failed: version required for maintenance",
				zap.Uint("event_id", storedIncident.ID))
			apiErrors.RaiseBadRequestErr(c, errors.New("version is required for maintenance events"))
			return
		}

		if !prepareIncidentPatch(c, logger, storedIncident, &incData) {
			logger.Warn("incident patch failed: validation or authorization error",
				zap.Uint("event_id", storedIncident.ID))
			return
		}

		updateFields(&incData, storedIncident)
		userID := getUserIDFromContext(c)

		status := db.IncidentStatus{
			IncidentID: storedIncident.ID,
			Status:     incData.Status,
			Text:       incData.Message,
			Timestamp:  incData.UpdateDate,
			CreatedBy:  userID,
		}

		storedIncident.Statuses = append(storedIncident.Statuses, status)
		storedIncident.Status = incData.Status
		if incData.Version != nil {
			storedIncident.Version = incData.Version
		}

		if !persistIncidentPatch(c, dbInst, logger, publisher, storedIncident, oldStatus, userID) {
			return
		}

		logger.Info("maintenance status transition",
			zap.Uint("eventID", storedIncident.ID),
			zap.String("to_status", string(incData.Status)),
			zap.Stringp("userID", userID),
			zap.Time("timestamp", incData.UpdateDate),
		)

		if err := reopenIncident(c, dbInst, logger, storedIncident, incData.Status); err != nil {
			return
		}

		inc, errDB := dbInst.GetIncident(c.Request.Context(), int(storedIncident.ID))
		if errDB != nil {
			logger.Error("incident patch: failed to retrieve updated event",
				zap.Uint("event_id", storedIncident.ID), zap.Error(errDB))
			apiErrors.RaiseInternalErr(c, errDB)
			return
		}

		c.JSON(http.StatusOK, toAPIEvent(inc, authorizedView))
	}
}

func reopenIncident(
	c *gin.Context, dbInst *db.DB, logger *zap.Logger,
	storedIncident *db.Incident, status event.Status,
) error {
	if status != event.IncidentReopened {
		return nil
	}
	logger.Info("reopening incident",
		zap.Uint("event_id", storedIncident.ID),
	)
	err := dbInst.ReOpenIncident(c.Request.Context(), storedIncident)
	if err != nil {
		if errors.Is(err, db.ErrVersionConflict) {
			logger.Warn("incident reopen failed: version conflict",
				zap.Uint("event_id", storedIncident.ID))
			apiErrors.RaiseConflictErr(c, apiErrors.ErrVersionConflict)
			return err
		}
		logger.Error("incident reopen failed: database error",
			zap.Uint("event_id", storedIncident.ID), zap.Error(err))
		apiErrors.RaiseInternalErr(c, err)
		return err
	}
	return nil
}

func validateEffectiveTypeAndImpact(effectiveType string, effectiveImpact int) error {
	if (effectiveType == event.TypeMaintenance || effectiveType == event.TypeInformation) && effectiveImpact != 0 {
		return apiErrors.ErrIncidentTypeImpactMismatch
	}
	if effectiveType == event.TypeIncident && effectiveImpact == 0 {
		return apiErrors.ErrIncidentTypeImpactMismatch
	}
	return nil
}

func validateStatusesPatch(incoming *PatchIncidentData, stored *db.Incident) error {
	if stored.Type == event.TypeInformation && !event.IsInformationStatus(incoming.Status) {
		return apiErrors.ErrIncidentPatchInfoStatus
	}

	if stored.Type == event.TypeMaintenance && !event.IsMaintenanceStatus(incoming.Status) {
		return apiErrors.ErrIncidentPatchMaintenanceStatus
	}

	if stored.Type == event.TypeIncident &&
		!event.IsIncidentOpenStatus(incoming.Status) &&
		!event.IsIncidentClosedStatus(incoming.Status) {
		return apiErrors.ErrIncidentPatchIncidentStatus
	}

	return nil
}

func checkPatchData(incoming *PatchIncidentData, stored *db.Incident) error {
	if incoming.Description != nil && utf8.RuneCountInString(*incoming.Description) > maxDescriptionLength {
		return apiErrors.ErrIncidentDescriptionTooLong
	}

	// The type is immutable. A type change is validated against the incoming
	// impact only, so it can leave the event in a state its new type forbids —
	// e.g. an open incident (no end_date) turned into a maintenance.
	if incoming.Type != "" && incoming.Type != stored.Type {
		return apiErrors.ErrIncidentPatchTypeForbidden
	}

	effectiveType := stored.Type
	effectiveImpact := *stored.Impact
	if incoming.Impact != nil {
		effectiveImpact = *incoming.Impact
	}
	if err := validateEffectiveTypeAndImpact(effectiveType, effectiveImpact); err != nil {
		return err
	}

	if err := validateStatusesPatch(incoming, stored); err != nil {
		return err
	}

	if stored.Type == event.TypeIncident {
		if err := checkIncidentPatchInterval(incoming, stored); err != nil {
			return err
		}

		return checkPatchDataForIncident(incoming, stored)
	}

	if incoming.EndDate != nil && stored.StartDate != nil && incoming.EndDate.Before(*stored.StartDate) {
		return apiErrors.ErrIncidentPatchEndDateBeforeStart
	}

	if stored.Type == event.TypeMaintenance &&
		(stored.Status == event.MaintenanceCompleted || stored.Status == event.MaintenanceCancelled) &&
		incoming.Status != event.MaintenanceCompleted && incoming.Status != event.MaintenanceCancelled {
		return apiErrors.ErrIncidentPatchClosedMaintenanceStatus
	}

	return nil
}

// checkIncidentPatchInterval validates the window a patch leaves behind instead
// of the incoming fields alone: a closed incident can move both dates at once,
// so an end date after the stored start can still land before the new start.
func checkIncidentPatchInterval(incoming *PatchIncidentData, stored *db.Incident) error {
	start := stored.StartDate
	if incoming.StartDate != nil {
		start = incoming.StartDate
	}

	if incoming.Status == event.IncidentResolved {
		// updateFields stores the resolution time as end_date, so a resolved
		// event ends at update_date whatever end_date the patch carries.
		if start != nil && !incoming.UpdateDate.After(*start) {
			return apiErrors.ErrIncidentPatchResolvedBeforeStart
		}

		return nil
	}

	end := stored.EndDate
	if incoming.EndDate != nil {
		end = incoming.EndDate
	}

	if start != nil && end != nil && !end.After(*start) {
		return apiErrors.ErrIncidentPatchEndDateNotAfterStart
	}

	return nil
}

func checkPatchDataForIncident(incoming *PatchIncidentData, stored *db.Incident) error {
	if stored.EndDate != nil {
		if !event.IsIncidentClosedStatus(incoming.Status) {
			return apiErrors.ErrIncidentPatchClosedStatus
		}

		if (incoming.StartDate != nil || incoming.EndDate != nil) && incoming.Status != event.IncidentChanged {
			return apiErrors.ErrIncidentPatchClosedStatus
		}

		return nil
	}

	if (incoming.Impact != nil && *incoming.Impact != *stored.Impact) &&
		incoming.Status != event.IncidentImpactChanged {
		return apiErrors.ErrIncidentPatchImpactStatusWrong
	}

	if incoming.StartDate != nil {
		return apiErrors.ErrIncidentPatchOpenedStartDate
	}

	return nil
}

func updateFields(income *PatchIncidentData, stored *db.Incident) {
	if *stored.Impact == 0 || stored.EndDate != nil {
		if income.StartDate != nil {
			stored.StartDate = income.StartDate
		}

		if income.EndDate != nil {
			stored.EndDate = income.EndDate
		}
	}

	if income.Title != nil {
		stored.Text = income.Title
	}

	if income.Description != nil {
		stored.Description = income.Description
	}

	if income.Impact != nil {
		stored.Impact = income.Impact
	}

	stored.Status = income.Status

	if income.Status == event.IncidentReopened {
		stored.EndDate = nil
	}

	if income.Status == event.IncidentResolved {
		stored.EndDate = &income.UpdateDate
	}

	// An info event closed without any end date gets the completion as its end. A
	// stored end date is kept: omitting the field means "unchanged".
	if income.Status == event.InfoCompleted && income.EndDate == nil && stored.EndDate == nil {
		stored.EndDate = &income.UpdateDate
	}
}

type PostIncidentExtractData struct {
	Components []int `json:"components" binding:"required,min=1,unique"`
}

// getComponentsToExtract checks that all requested components belong to the incident
// and that at least one component remains after extraction.
func getComponentsToExtract(
	requestedIDs []int, storedComponents []db.Component,
) ([]db.Component, error) {
	storedMap := make(map[int]db.Component, len(storedComponents))
	for _, sc := range storedComponents {
		storedMap[int(sc.ID)] = sc
	}

	moved := make([]db.Component, 0, len(requestedIDs))
	for _, id := range requestedIDs {
		sc, ok := storedMap[id]
		if !ok {
			return nil, fmt.Errorf("component %d is not in the incident", id)
		}
		moved = append(moved, sc)
	}

	if len(moved) == len(storedComponents) {
		return nil, errors.New("can not move all components to the new incident, keep at least one")
	}

	return moved, nil
}

func PostIncidentExtractHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("start to extract components to the new incident")
		storedInc, ok := getEventFromContext(c)
		if !ok {
			logger.Error("event not found or invalid type in context")
			apiErrors.RaiseInternalErr(c, errors.New("internal context error"))
			return
		}

		// Extract is only available for operators and admins.
		role, ok := getRoleFromContext(c, logger)
		if !ok {
			return
		}
		if !role.CanApprove() {
			logger.Debug("extract denied: insufficient role", zap.Int("role", int(role)))
			apiErrors.RaiseForbiddenErr(c, apiErrors.ErrExtractForbiddenRole)
			return
		}

		// Extract is only available for incident type events.
		if storedInc.Type != event.TypeIncident {
			logger.Debug("extract denied: event type is not incident", zap.String("type", storedInc.Type))
			apiErrors.RaiseForbiddenErr(c, apiErrors.ErrExtractForbiddenType)
			return
		}

		var incData PostIncidentExtractData
		if err := c.ShouldBindBodyWithJSON(&incData); err != nil {
			logger.Warn("component extraction failed: invalid request body", zap.Error(err))
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		logger.Debug(
			"extract components from the incident",
			zap.Any("components", incData.Components),
			zap.Uint("incident_id", storedInc.ID),
		)

		movedComponents, err := getComponentsToExtract(incData.Components, storedInc.Components)
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		inc, err := dbInst.ExtractComponentsToNewIncident(
			c.Request.Context(),
			movedComponents,
			storedInc,
			*storedInc.Impact,
			*storedInc.Text,
			storedInc.Description)
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.JSON(http.StatusOK, toAPIEvent(inc, authorizedView))
	}
}

type Component struct {
	ComponentID
	Attributes []ComponentAttribute `json:"attributes"`
	Name       string               `json:"name"`
}

type ComponentAvailability struct {
	ComponentID
	Name         string                `json:"name"`
	Availability []MonthlyAvailability `json:"availability"`
	Region       string                `json:"region"`
}

// AvailabilityWindow describes the effective reporting window of a
// GET /v2/availability response.
type AvailabilityWindow struct {
	Start  time.Time `json:"start"`
	End    time.Time `json:"end"`
	Months int       `json:"months"`
}

type ComponentID struct {
	ID int `json:"id" uri:"id" binding:"required,gte=0,lte=2147483647"`
}

// ComponentAttribute provides additional attributes for component.
// Available list of possible attributes are:
// 1. type
// 2. region
// 3. category
// All of them are required for creation.
type ComponentAttribute struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

var availableAttrs = map[string]struct{}{ //nolint:gochecknoglobals
	"type":     {},
	"region":   {},
	"category": {},
}

type MonthlyAvailability struct {
	Year       int     `json:"year"`
	Month      int     `json:"month"`      // Number of the month (1 - 12)
	Percentage float64 `json:"percentage"` // Percent (0 - 100 / example: 95.23478)
}

// toAPIComponent maps a component from the database layer to the API response
// model. Attributes is always a non-nil slice so that the required JSON field
// is present as [] even when the component has no attribute rows.
func toAPIComponent(comp db.Component) Component {
	attrs := make([]ComponentAttribute, len(comp.Attrs))
	for i, attr := range comp.Attrs {
		attrs[i] = ComponentAttribute{Name: attr.Name, Value: attr.Value}
	}

	return Component{
		ComponentID: ComponentID{ID: int(comp.ID)},
		Attributes:  attrs,
		Name:        comp.Name,
	}
}

func GetComponentsHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve components")

		r, err := dbInst.GetComponentsWithValues(c.Request.Context())
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		components := make([]Component, len(r))
		for i := range r {
			components[i] = toAPIComponent(r[i])
		}

		c.JSON(http.StatusOK, components)
	}
}

func GetComponentHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve component")

		var compID ComponentID
		if err := c.ShouldBindUri(&compID); err != nil {
			apiErrors.RaiseBadRequestErr(c, apiErrors.ErrComponentInvalidFormat)
			return
		}

		r, err := dbInst.GetComponent(c.Request.Context(), compID.ID)
		if err != nil {
			if errors.Is(err, db.ErrDBComponentDSNotExist) {
				apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrComponentDSNotExist)
				return
			}
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.JSON(http.StatusOK, toAPIComponent(*r))
	}
}

type PostComponentData struct {
	Attributes []ComponentAttribute `json:"attrs" binding:"required"`
	Name       string               `json:"name" binding:"required"`
}

func PostComponentHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("create a component")

		var component PostComponentData
		if err := c.ShouldBindBodyWithJSON(&component); err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		if err := checkComponentAttrs(component.Attributes); err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		attrs := make([]db.ComponentAttr, len(component.Attributes))
		for i, attr := range component.Attributes {
			attrs[i] = db.ComponentAttr{
				Name:  attr.Name,
				Value: attr.Value,
			}
		}

		compDB := &db.Component{
			Name:  component.Name,
			Attrs: attrs,
		}

		componentID, err := dbInst.SaveComponent(c.Request.Context(), compDB)
		if err != nil {
			if errors.Is(err, db.ErrDBComponentExists) {
				apiErrors.RaiseBadRequestErr(c, apiErrors.ErrComponentExist)
				return
			}
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.JSON(http.StatusCreated, Component{
			ComponentID: ComponentID{int(componentID)},
			Attributes:  component.Attributes,
			Name:        component.Name,
		})
	}
}

func checkComponentAttrs(attrs []ComponentAttribute) error {
	//nolint:nolintlint,mnd
	// Check total number of attributes
	// this magic number will be changed in the next iteration
	if len(attrs) != 3 {
		return apiErrors.ErrComponentAttrInvalidFormat
	}

	// Track seen attribute names to detect duplicates
	seen := make(map[string]bool)

	// Verify all required attributes exist exactly once
	for _, attr := range attrs {
		if _, exists := availableAttrs[attr.Name]; !exists {
			return apiErrors.ErrComponentAttrInvalidFormat
		}

		// Check for duplicate attributes
		if seen[attr.Name] {
			return apiErrors.ErrComponentAttrInvalidFormat
		}
		seen[attr.Name] = true
	}

	// Verify all required attributes were found
	for requiredAttr := range availableAttrs {
		if !seen[requiredAttr] {
			return apiErrors.ErrComponentAttrInvalidFormat
		}
	}

	return nil
}

type APIGetAvailabilityQuery struct {
	StartDate *time.Time `form:"start_date" binding:"omitempty"`
	EndDate   *time.Time `form:"end_date" binding:"omitempty"`
}

func GetComponentsAvailabilityHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug("retrieve availability of components")

		var query APIGetAvailabilityQuery
		if err := c.ShouldBindQuery(&query); err != nil {
			apiErrors.RaiseBadRequestErr(c, apiErrors.ErrAvailabilityQueryInvalidFormat)
			return
		}

		start, end, err := availabilityWindow(query.StartDate, query.EndDate, time.Now().UTC())
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		ctx := c.Request.Context()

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

		months := availabilityMonths(start, end)
		outagesByComponent := mergeComponentOutages(outages)

		availability := make([]*ComponentAvailability, len(components))
		for index, comp := range components {
			monthly := buildMonthlyAvailability(months, start, end, outagesByComponent[comp.ID])
			sortComponentAvailability(monthly)

			availability[index] = &ComponentAvailability{
				ComponentID:  ComponentID{int(comp.ID)},
				Region:       componentRegion(comp),
				Name:         comp.Name,
				Availability: monthly,
			}
		}

		c.JSON(http.StatusOK, gin.H{
			"data": availability,
			"window": AvailabilityWindow{
				Start:  start,
				End:    end,
				Months: len(months),
			},
		})
	}
}

func componentRegion(comp db.Component) string {
	for _, attr := range comp.Attrs {
		if attr.Name == "region" {
			return attr.Value
		}
	}
	return ""
}

type availabilityInterval struct {
	start time.Time
	end   time.Time
}

// mergeComponentOutages groups outage rows by component and merges overlapping
// or touching intervals. An incident linked to several components stays in
// each component's group; only same-component overlaps are deduplicated.
func mergeComponentOutages(outages []db.ComponentOutage) map[uint][]availabilityInterval {
	grouped := make(map[uint][]availabilityInterval, len(outages))
	for _, outage := range outages {
		grouped[outage.ComponentID] = append(grouped[outage.ComponentID], availabilityInterval{
			start: outage.Start,
			end:   outage.End,
		})
	}

	for componentID, intervals := range grouped {
		sort.Slice(intervals, func(i, j int) bool {
			if intervals[i].start.Equal(intervals[j].start) {
				return intervals[i].end.Before(intervals[j].end)
			}
			return intervals[i].start.Before(intervals[j].start)
		})

		merged := make([]availabilityInterval, 0, len(intervals))
		for _, interval := range intervals {
			last := len(merged) - 1
			if last < 0 || interval.start.After(merged[last].end) {
				merged = append(merged, interval)
				continue
			}
			if interval.end.After(merged[last].end) {
				merged[last].end = interval.end
			}
		}
		grouped[componentID] = merged
	}

	return grouped
}

// availabilityWindowMonths is the default and maximum reporting window: the
// monthly report contract is the trailing 12 months.
const availabilityWindowMonths = 12

// availabilityWindow resolves the reporting window. Without parameters it is
// the trailing 12 months ending with the current month. now is truncated to
// seconds, and a requested end in the future is capped at now.
func availabilityWindow(queryStart, queryEnd *time.Time, now time.Time) (time.Time, time.Time, error) {
	now = now.UTC().Truncate(time.Second)

	end := now
	if queryEnd != nil {
		end = queryEnd.UTC()
		if end.After(now) {
			end = now
		}
	}

	start := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, time.UTC).
		AddDate(0, -(availabilityWindowMonths - 1), 0)
	if queryStart != nil {
		start = queryStart.UTC()
	}

	if !start.Before(end) || end.After(start.AddDate(0, availabilityWindowMonths, 0)) {
		return time.Time{}, time.Time{}, apiErrors.ErrAvailabilityQueryInvalidFormat
	}

	return start, end, nil
}

// availabilityMonths lists the calendar months that intersect [start, end]. A
// month that only touches the end boundary (end is exactly its first instant)
// has no overlap and is not listed.
func availabilityMonths(start, end time.Time) []time.Time {
	first := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC)
	last := time.Date(end.Year(), end.Month(), 1, 0, 0, 0, 0, time.UTC)
	if end.Equal(last) {
		last = last.AddDate(0, -1, 0)
	}

	months := make([]time.Time, 0, availabilityWindowMonths+1)
	for month := first; !month.After(last); month = month.AddDate(0, 1, 0) {
		months = append(months, month)
	}

	return months
}

func buildMonthlyAvailability(
	months []time.Time, start, end time.Time, intervals []availabilityInterval,
) []MonthlyAvailability {
	monthlyAvailability := make([]MonthlyAvailability, 0, len(months))
	for _, month := range months {
		monthStart := month
		monthEnd := month.AddDate(0, 1, 0)
		windowStart := laterTime(monthStart, start)
		windowEnd := earlierTime(monthEnd, end)

		downtime := downtimeOverlap(intervals, windowStart, windowEnd)
		total := overlapDuration(monthStart, monthEnd, start, end)

		monthlyAvailability = append(monthlyAvailability, MonthlyAvailability{
			Year:       month.Year(),
			Month:      int(month.Month()),
			Percentage: availabilityPercentage(downtime, total),
		})
	}

	return monthlyAvailability
}

// availabilityPercentage converts merged downtime inside a month into the
// reported availability. A month with no requested time at all keeps 100.
func availabilityPercentage(downtime, total time.Duration) float64 {
	const (
		precisionFactor = 100000
		fullPercentage  = 100.0
	)

	if total <= 0 {
		return fullPercentage
	}

	percentage := fullPercentage * (1 - downtime.Seconds()/total.Seconds())
	percentage = math.Min(fullPercentage, math.Max(0, percentage))

	return math.Round(percentage*precisionFactor) / precisionFactor
}

func downtimeOverlap(intervals []availabilityInterval, start, end time.Time) time.Duration {
	var total time.Duration
	for _, interval := range intervals {
		total += overlapDuration(interval.start, interval.end, start, end)
	}
	return total
}

func overlapDuration(start, end, otherStart, otherEnd time.Time) time.Duration {
	overlapStart := laterTime(start, otherStart)
	overlapEnd := earlierTime(end, otherEnd)
	if !overlapEnd.After(overlapStart) {
		return 0
	}
	return overlapEnd.Sub(overlapStart)
}

func laterTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func earlierTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func sortComponentAvailability(availabilities []MonthlyAvailability) {
	sort.Slice(availabilities, func(i, j int) bool {
		if availabilities[i].Year == availabilities[j].Year {
			return availabilities[i].Month > availabilities[j].Month
		}
		return availabilities[i].Year > availabilities[j].Year
	})
}

type EventUpdateData struct {
	ID        int          `json:"id"`
	Status    event.Status `json:"status"`
	Text      string       `json:"text"`
	Timestamp time.Time    `json:"timestamp"`
}

// selectEventUpdate returns the stored row addressed by its persistent ID.
// Description rows are not part of the updates array, so they are never
// addressable through this endpoint.
func selectEventUpdate(updates []db.IncidentStatus, updateID int) (*db.IncidentStatus, bool) {
	for i := range updates {
		if int(updates[i].ID) == updateID && updates[i].Status != statusDescription {
			return &updates[i], true
		}
	}

	return nil, false
}

func bindAndValidatePatchEventUpdate(c *gin.Context) (int, int, string, error) {
	type updateData struct {
		IncidentID int  `uri:"eventID" binding:"required,gt=0"`
		UpdateID   *int `uri:"updateID" binding:"required,gte=0"`
	}

	type PatchEventUpdateData struct {
		Text string `json:"text" binding:"required"`
	}

	var updData updateData

	if err := c.ShouldBindUri(&updData); err != nil {
		return 0, 0, "", err
	}

	var patchData PatchEventUpdateData
	if err := c.ShouldBindJSON(&patchData); err != nil {
		return 0, 0, "", err
	}

	if utf8.RuneCountInString(patchData.Text) > maxDescriptionLength {
		return 0, 0, "", apiErrors.ErrUpdateTextTooLong
	}

	return updData.IncidentID, *updData.UpdateID, patchData.Text, nil
}

// allowEventUpdatePatch reports whether the caller may rewrite an update of the
// stored event: an operator or admin at any time, or its creator while the
// event is open.
func allowEventUpdatePatch(
	c *gin.Context, logger *zap.Logger, role rbac.Role, stored *db.Incident,
) bool {
	if role.CanApprove() {
		return true
	}

	userID := getUserIDFromContext(c)
	if !role.CanCreate() || userID == nil || stored.CreatedBy == nil || *userID != *stored.CreatedBy {
		logger.Debug("event update patch denied: caller is neither an operator nor the event creator",
			zap.Int("role", int(role)),
			zap.Stringp("user_id", userID),
			zap.Stringp("created_by", stored.CreatedBy),
		)
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return false
	}

	if stored.EndDate != nil {
		logger.Debug("event update patch denied: event is closed",
			zap.Uint("event_id", stored.ID),
			zap.Timep("end_date", stored.EndDate),
		)
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return false
	}

	return true
}

func PatchEventUpdateTextHandler(dbInst *db.DB, logger *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		logger.Debug(
			"Patching text for event update",
			zap.String("eventID", c.Param("eventID")),
			zap.String("updateID", c.Param("updateID")),
		)

		incID, updID, text, err := bindAndValidatePatchEventUpdate(c)
		if err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return
		}

		storedInc, ok := getEventFromContext(c)
		if !ok {
			logger.Error("event not found or invalid type in context")
			apiErrors.RaiseInternalErr(c, errors.New("internal context error"))
			return
		}

		role, ok := getRoleFromContext(c, logger)
		if !ok {
			return
		}

		if !allowEventUpdatePatch(c, logger, role, storedInc) {
			return
		}

		// Update existence check.
		updates, err := dbInst.GetEventUpdates(c.Request.Context(), uint(incID))
		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		targetUPD, ok := selectEventUpdate(updates, updID)
		if !ok {
			apiErrors.RaiseStatusNotFoundErr(c, apiErrors.ErrUpdateDSNotExist)
			return
		}

		targetUPD.Text = text
		targetUPD.ModifiedBy = getUserIDFromContext(c)

		updated, err := dbInst.ModifyEventUpdate(c.Request.Context(), *targetUPD)

		if err != nil {
			apiErrors.RaiseInternalErr(c, err)
			return
		}

		c.JSON(http.StatusOK, EventUpdateData{
			ID:        int(updated.ID),
			Status:    updated.Status,
			Text:      updated.Text,
			Timestamp: updated.Timestamp,
		})
	}
}

// mapEventUpdates maps stored status rows to the API updates array. Rows with
// status "description" are not status entries: they are dropped from the array
// and the latest one is returned as the event description.
// statusDescription marks an update row that carries a description change rather
// than a status change; the API folds it into the event description field.
const statusDescription event.Status = "description"

func mapEventUpdates(
	statuses []db.IncidentStatus, isAuth bool, eventStatus event.Status,
	endDate *time.Time, eventType string,
) ([]EventUpdateData, string) {
	updates := make([]EventUpdateData, 0, len(statuses))
	var latestDescription string
	// "changed" and "impact changed" are not status changes: they collapse to the
	// previous normalized status. Seeding that with the event status keeps a
	// leading such row from collapsing to an empty value.
	lastStatus := normalizeStatus(eventStatus, endDate, eventType)
	for _, s := range statuses {
		if !isAuth && isInternalStatus(s.Status) {
			continue
		}
		if s.Status == statusDescription {
			latestDescription = s.Text
			continue
		}
		status := normalizeStatus(s.Status, endDate, eventType)
		if status == event.IncidentChanged || status == event.IncidentImpactChanged {
			status = lastStatus
		}
		lastStatus = status
		updates = append(updates, EventUpdateData{
			ID:        int(s.ID),
			Status:    status,
			Text:      s.Text,
			Timestamp: s.Timestamp,
		})
	}

	return updates, latestDescription
}

// eventStatus normalizes the stored event status. "changed" and "impact changed"
// annotate a change rather than denote a state, so they are collapsed to the
// previous status from the update history, matching the updates sequence. It
// walks the full history, so unlike updates[] the result does not depend on the
// caller's visibility.
func eventStatus(inc *db.Incident) event.Status {
	status := normalizeStatus(inc.Status, inc.EndDate, inc.Type)
	if status != event.IncidentChanged && status != event.IncidentImpactChanged {
		return status
	}

	prev := status
	for _, s := range inc.Statuses {
		if s.Status == statusDescription {
			continue
		}
		row := normalizeStatus(s.Status, inc.EndDate, inc.Type)
		if row == event.IncidentChanged || row == event.IncidentImpactChanged {
			row = prev
		}
		prev = row
	}

	return prev
}

// normalizeStatus maps non-canonical status values stored in the database to
// their canonical form. "changed" and "impact changed" are not status changes;
// they are collapsed to the previous status by eventStatus and mapEventUpdates.
// OutDatedSystem without an end date is kept verbatim: it has no canonical
// terminal status, and consumers map it to the previous status.
func normalizeStatus(raw event.Status, endDate *time.Time, eventType string) event.Status {
	switch raw {
	case "analyzing":
		return event.IncidentAnalysing
	case "in progress":
		return event.MaintenanceInProgress
	case "scheduled":
		return event.MaintenancePlanned
	case event.OutDatedSystem:
		if endDate == nil {
			return raw
		}
		switch eventType {
		case event.TypeIncident:
			return event.IncidentResolved
		case event.TypeInformation:
			return event.InfoCompleted
		default:
			return event.MaintenanceCompleted
		}
	default:
		return raw
	}
}

// isInternalStatus returns true for statuses that should not be exposed to public (non-authenticated) users.
func isInternalStatus(status event.Status) bool {
	switch status {
	case event.MaintenancePendingReview, event.MaintenanceReviewed:
		return true
	default:
		return false
	}
}

// isCancelledWithoutPublicStatus returns true if a cancelled maintenance event never reached
// a public active status and should be hidden from non-authenticated users.
func isCancelledWithoutPublicStatus(inc *db.Incident) bool {
	if inc.Type != event.TypeMaintenance || inc.Status != event.MaintenanceCancelled {
		return false
	}
	for _, s := range inc.Statuses {
		switch s.Status { //nolint:exhaustive
		case event.MaintenancePlanned, event.MaintenanceInProgress,
			event.MaintenanceModified, event.MaintenanceCompleted:
			return false
		}
	}
	return true
}

func getRoleFromContext(c *gin.Context, logger *zap.Logger) (rbac.Role, bool) {
	roleVal, exists := c.Get(RoleContextKey)
	if !exists {
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return rbac.NoRole, false
	}

	role, ok := roleVal.(rbac.Role)
	if !ok {
		logger.Error("role in context is not of type rbac.Role")
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return rbac.NoRole, false
	}

	return role, true
}

func getUserIDFromContext(c *gin.Context) *string {
	if userID, exists := c.Get(UserIDContextKey); exists {
		if uid, ok := userID.(string); ok && uid != "" {
			return &uid
		}
	}
	return nil
}

// getUserEmailFromContext returns the verified address from the token, or nil when the
// token carries no email claim (HMAC and service tokens).
func getUserEmailFromContext(c *gin.Context) *string {
	if email, exists := c.Get(UserEmailContextKey); exists {
		if e, ok := email.(string); ok && e != "" {
			return &e
		}
	}
	return nil
}

func resolveMaintenanceCreateStatus(role rbac.Role) (event.Status, error) {
	switch {
	case role >= rbac.Operator:
		return event.MaintenancePlanned, nil
	case role >= rbac.Creator:
		return event.MaintenancePendingReview, nil
	default:
		return "", apiErrors.ErrInsufficientRole
	}
}

func allowMaintenancePatch(
	c *gin.Context, logger *zap.Logger, role rbac.Role, stored *db.Incident, incoming *PatchIncidentData,
) bool {
	switch {
	case role >= rbac.Operator:
		// operator and admin are event admins: unrestricted PATCH on any maintenance event.
		return true
	case role >= rbac.Creator:
		return allowMaintenancePatchAsCreator(c, logger, stored, incoming)
	default:
		logger.Warn("maintenance patch denied: insufficient role",
			zap.Int("role", int(role)),
			zap.String("stored_status", string(stored.Status)),
			zap.String("incoming_status", string(incoming.Status)),
		)
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return false
	}
}

func allowMaintenancePatchAsCreator(
	c *gin.Context, logger *zap.Logger, stored *db.Incident, incoming *PatchIncidentData,
) bool {
	userID := getUserIDFromContext(c)
	if userID == nil || stored.CreatedBy == nil || *userID != *stored.CreatedBy {
		logger.Debug("maintenance patch denied: creator can only modify own events",
			zap.Stringp("user_id", userID),
			zap.Stringp("created_by", stored.CreatedBy),
		)
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrAuthForbidden)
		return false
	}

	if stored.Status != event.MaintenancePendingReview {
		logger.Debug("maintenance patch denied: creator can only modify events in 'pending_review' status",
			zap.String("stored_status", string(stored.Status)),
			zap.String("incoming_status", string(incoming.Status)),
		)
		apiErrors.RaiseConflictErr(c, apiErrors.ErrMaintenanceStatusTransitionConflict)
		return false
	}

	if incoming.Status == event.MaintenancePendingReview ||
		incoming.Status == event.MaintenanceCancelled {
		return true
	}

	logger.Debug("maintenance patch denied: creator attempted invalid status transition",
		zap.String("stored_status", string(stored.Status)),
		zap.String("incoming_status", string(incoming.Status)),
		zap.String("allowed_statuses", "pending_review, cancelled"),
	)
	apiErrors.RaiseConflictErr(c, apiErrors.ErrMaintenanceStatusTransitionConflict)
	return false
}

func prepareIncidentCreate(
	c *gin.Context, logger *zap.Logger, incData *IncidentData, pub *notification.Publisher,
) bool {
	incData.StartDate = incData.StartDate.UTC()
	if incData.EndDate != nil {
		*incData.EndDate = incData.EndDate.UTC()
	}

	if err := validateEventCreation(*incData); err != nil {
		apiErrors.RaiseBadRequestErr(c, err)
		return false
	}

	role, ok := getRoleFromContext(c, logger)
	if !ok {
		return false
	}

	if role.IsReporter() && !isSystemIncident(*incData) {
		logger.Warn("incident creation denied: reporter role may only create system incidents",
			zap.String("type", incData.Type),
		)
		apiErrors.RaiseForbiddenErr(c, apiErrors.ErrInsufficientRole)
		return false
	}

	if incData.Type == event.TypeMaintenance {
		if err := validateMaintenanceCreation(*incData); err != nil {
			apiErrors.RaiseBadRequestErr(c, err)
			return false
		}

		if !resolveContactEmail(c, incData, pub) {
			return false
		}

		status, err := resolveMaintenanceCreateStatus(role)
		if err != nil {
			apiErrors.RaiseForbiddenErr(c, err)
			return false
		}
		incData.Status = status
	}

	return true
}

// resolveContactEmail settles the creator address: an explicitly supplied one wins and
// is domain-checked, otherwise the verified address from the token is used. Tokens
// without an email claim leave it empty, which only limits who gets notified.
func resolveContactEmail(c *gin.Context, incData *IncidentData, pub *notification.Publisher) bool {
	if incData.ContactEmail == "" {
		if email := getUserEmailFromContext(c); email != nil {
			incData.ContactEmail = *email
		}

		return true
	}

	if !pub.AllowsDomain(incData.ContactEmail) {
		apiErrors.RaiseBadRequestErr(c, apiErrors.NewErrMaintenanceContactEmailDomain(pub.AllowedDomains()))
		return false
	}

	return true
}

// isSystemIncident reports whether the payload is a machine-reported incident,
// the only event shape a reporter role is allowed to create.
func isSystemIncident(incData IncidentData) bool {
	return incData.Type == event.TypeIncident && incData.System != nil && *incData.System
}

func prepareIncidentPatch(
	c *gin.Context, logger *zap.Logger, storedIncident *db.Incident, incData *PatchIncidentData,
) bool {
	incData.UpdateDate = incData.UpdateDate.UTC()
	if incData.StartDate != nil {
		*incData.StartDate = incData.StartDate.UTC()
	}
	if incData.EndDate != nil {
		*incData.EndDate = incData.EndDate.UTC()
	}

	if err := checkPatchData(incData, storedIncident); err != nil {
		apiErrors.RaiseBadRequestErr(c, err)
		return false
	}

	if storedIncident.Type == event.TypeMaintenance {
		role, ok := getRoleFromContext(c, logger)
		if !ok {
			return false
		}
		if !allowMaintenancePatch(c, logger, role, storedIncident, incData) {
			return false
		}
	}

	return true
}

func getEventFromContext(c *gin.Context) (*db.Incident, bool) {
	val, exists := c.Get("event")
	if !exists {
		return nil, false
	}
	evnt, ok := val.(*db.Incident)
	return evnt, ok
}
