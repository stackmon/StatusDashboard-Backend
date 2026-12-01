package v2

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	apiErrors "github.com/stackmon/otc-status-dashboard/internal/api/errors"
	"github.com/stackmon/otc-status-dashboard/internal/conf"
	"github.com/stackmon/otc-status-dashboard/internal/db"
	"github.com/stackmon/otc-status-dashboard/internal/event"
)

func TestBindAndValidatePatchEventUpdateText(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		expectErr error
	}{
		{
			name: "1500 characters are accepted",
			text: strings.Repeat("a", maxDescriptionLength),
		},
		{
			name:      "1501 characters are rejected",
			text:      strings.Repeat("a", maxDescriptionLength+1),
			expectErr: apiErrors.ErrUpdateTextTooLong,
		},
		{
			name: "the limit counts runes",
			text: strings.Repeat("ж", maxDescriptionLength),
		},
		{
			name:      "one rune over the limit is rejected",
			text:      strings.Repeat("ж", maxDescriptionLength+1),
			expectErr: apiErrors.ErrUpdateTextTooLong,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)

			body, err := json.Marshal(map[string]string{"text": tc.text})
			require.NoError(t, err)

			c.Request = httptest.NewRequest(http.MethodPatch, "/v2/events/3/updates/5", bytes.NewReader(body))
			c.Request.Header.Set("Content-Type", "application/json")
			c.Params = gin.Params{{Key: "eventID", Value: "3"}, {Key: "updateID", Value: "5"}}

			incID, updID, text, err := bindAndValidatePatchEventUpdate(c)

			if tc.expectErr != nil {
				require.ErrorIs(t, err, tc.expectErr)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, 3, incID)
			assert.Equal(t, 5, updID)
			assert.Equal(t, tc.text, text)
		})
	}
}

func TestPatchEventUpdateTextTooLongReturnsBadRequest(t *testing.T) {
	impact := 2
	stored := &db.Incident{ID: 1, Type: event.TypeIncident, Impact: &impact}

	d, err := db.New(&conf.Config{DB: unreachableDSN})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PATCH("/v2/events/:eventID/updates/:updateID", func(c *gin.Context) {
		c.Set("event", stored)
		c.Next()
	}, PatchEventUpdateTextHandler(d, zap.NewNop()))

	body, err := json.Marshal(map[string]string{"text": strings.Repeat("a", maxDescriptionLength+1)})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPatch, "/v2/events/1/updates/2", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code)
}
