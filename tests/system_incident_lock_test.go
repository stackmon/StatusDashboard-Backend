package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/stackmon/otc-status-dashboard/internal/api/v2"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

// TestSystemIncidentCreationSerializedByImpact posts one system incident per
// component at the same time. All calls must converge on the single system
// incident created for the impact instead of creating one incident per caller.
func TestSystemIncidentCreationSerializedByImpact(t *testing.T) {
	r := initTests(t)
	truncateIncidents(t)

	impact := 2
	system := true
	start := time.Now().UTC()
	componentIDs := []int{1, 2, 3, 4}

	sqlDB := openRawDB(t)
	activeSystemIncidents := "system AND type = 'incident' AND end_date IS NULL AND impact = $1"
	require.Equal(t, int64(0), tableCount(t, sqlDB, "incident", activeSystemIncidents, impact))

	type outcome struct {
		componentID int
		incidentID  int
		status      int
		body        string
	}

	gate := make(chan struct{})
	results := make(chan outcome, len(componentIDs))
	var wg sync.WaitGroup

	for _, componentID := range componentIDs {
		payload, err := json.Marshal(v2.IncidentData{
			Title:       "concurrent system incident",
			Description: "same impact from concurrent callers",
			Impact:      &impact,
			Components:  []int{componentID},
			StartDate:   start,
			System:      &system,
			Type:        event.TypeIncident,
		})
		require.NoError(t, err)

		wg.Add(1)
		go func(id int, body []byte) {
			defer wg.Done()
			<-gate

			w := httptest.NewRecorder()
			req, reqErr := http.NewRequest(http.MethodPost, v2IncidentsEndpoint, bytes.NewReader(body))
			if reqErr != nil {
				results <- outcome{componentID: id, body: reqErr.Error()}
				return
			}
			req.Header.Set("Authorization", "Bearer "+adminToken)
			r.ServeHTTP(w, req)

			res := outcome{componentID: id, status: w.Code, body: w.Body.String()}
			if w.Code == http.StatusOK {
				var resp v2.PostIncidentResp
				if unmarshalErr := json.Unmarshal(w.Body.Bytes(), &resp); unmarshalErr == nil &&
					len(resp.Result) == 1 {
					res.incidentID = resp.Result[0].IncidentID
				}
			}
			results <- res
		}(componentID, payload)
	}

	close(gate)
	wg.Wait()
	close(results)

	incidentID := 0
	for res := range results {
		require.Equalf(t, http.StatusOK, res.status, "component %d: %s", res.componentID, res.body)
		require.NotZerof(t, res.incidentID, "component %d: %s", res.componentID, res.body)

		if incidentID == 0 {
			incidentID = res.incidentID
			continue
		}
		assert.Equal(t, incidentID, res.incidentID,
			"component %d was attached to a different system incident", res.componentID)
	}

	incident := v2GetEvent(t, r, incidentID)
	assert.True(t, *incident.System)
	assert.ElementsMatch(t, componentIDs, incident.Components)

	assert.Equal(t, int64(1), tableCount(t, sqlDB, "incident", activeSystemIncidents, impact))
}
