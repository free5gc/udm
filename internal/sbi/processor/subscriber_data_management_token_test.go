package processor

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	"github.com/free5gc/udm/internal/sbi/consumer"
	mockapp "github.com/free5gc/udm/pkg/mockapp"
)

// The token request for nudr-dr fails (the NRF is closed: connection refused), so
// oauth.GetTokenCtx returns an error with a nil ProblemDetails.
func TestGetIdTranslationResultProcedure_TokenError(t *testing.T) {
	nrf := httptest.NewServer(http.NotFoundHandler())
	nrfURI := nrf.URL
	nrf.Close()

	mockApp := mockapp.NewMockApp(gomock.NewController(t))
	testConsumer, err := consumer.NewConsumer(mockApp)
	require.NoError(t, err)
	testProcessor, err := NewProcessor(mockApp)
	require.NoError(t, err)
	mockApp.EXPECT().Consumer().Return(testConsumer).AnyTimes()
	mockApp.EXPECT().Context().Return(&udm_context.UDMContext{
		OAuth2Required: true,
		NrfUri:         nrfURI,
		NfId:           "1",
	}).AnyTimes()

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	require.NotPanics(t, func() { testProcessor.GetIdTranslationResultProcedure(c, "msisdn-0900000001") })
	require.Equal(t, http.StatusInternalServerError, rec.Code)

	// Exactly one ProblemDetails: the procedure must stop after the token error.
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	var pd models.ProblemDetails
	require.NoError(t, dec.Decode(&pd))
	require.Equal(t, "SYSTEM_FAILURE", pd.Cause)
	require.False(t, dec.More(), "response body: %s", rec.Body.String())
}
