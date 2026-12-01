package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "github.com/stackmon/otc-status-dashboard/internal/api/v2"
)

func getAvailabilitySummary(t *testing.T, r *gin.Engine) v2.AvailabilitySummary {
	t.Helper()

	w := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, v2AvailabilitySummaryEndpoint, nil)
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var summary v2.AvailabilitySummary
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &summary))

	return summary
}

// TestV2AvailabilitySummaryIncludesSoftDeletedComponents pins the lifecycle
// contract to the database boundary: GetComponentsWithValues must return
// soft-deleted components. A component deleted during the current month is
// inactive only for the current month; the earlier months of the six-month
// window must still count it. If the query starts filtering deleted_at, the
// component disappears entirely and the count no longer grows.
func TestV2AvailabilitySummaryIncludesSoftDeletedComponents(t *testing.T) {
	truncateIncidents(t)
	r := initTests(t)

	before := getAvailabilitySummary(t, r)

	sqlDB := openRawDB(t)

	now := time.Now().UTC()
	createdAt := now.AddDate(0, -3, 0)
	name := fmt.Sprintf("summary-soft-deleted-%d", now.UnixNano())

	var id int
	require.NoError(t, sqlDB.QueryRow(
		`INSERT INTO component (name, created_at, modified_at, deleted_at)
		 VALUES ($1, $2, $3, $4) RETURNING id`,
		name, createdAt, now, now,
	).Scan(&id))
	t.Cleanup(func() {
		_, err := sqlDB.Exec(`DELETE FROM component WHERE id = $1`, id)
		require.NoError(t, err)
	})

	after := getAvailabilitySummary(t, r)

	assert.Equal(t, before.ComponentsTotal+1, after.ComponentsTotal,
		"a component soft-deleted during the current month must still count for earlier months")
}
