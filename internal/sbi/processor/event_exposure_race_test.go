package processor

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	mockapp "github.com/free5gc/udm/pkg/mockapp"
	"github.com/free5gc/util/idgenerator"
)

// Requests for the EE subscriptions of one UE are handled at the same time (free5gc/free5gc#1590). Run with -race.
func TestConcurrentEeSubscriptionsOfOneUe(t *testing.T) {
	const requests = 100
	const gpsi = "msisdn-0900000000"

	for _, ueIdentity := range []string{gpsi, "extgroupid-1", "anyUE"} {
		t.Run(ueIdentity, func(t *testing.T) {
			udmContext := &udm_context.UDMContext{
				EeSubscriptionIDGenerator: idgenerator.NewGenerator(1, requests),
			}
			ue := udmContext.NewUdmUe("imsi-208930000000001")
			ue.Gpsi = gpsi
			ue.ExternalGroupID = "extgroupid-1"

			mockApp := mockapp.NewMockApp(gomock.NewController(t))
			mockApp.EXPECT().Context().Return(udmContext).AnyTimes()
			processor, err := NewProcessor(mockApp)
			require.NoError(t, err)

			atOnce := func(request func(c *gin.Context, subscriptionID string)) {
				var wg sync.WaitGroup
				for id := 1; id <= requests; id++ {
					wg.Go(func() {
						c, _ := gin.CreateTestContext(httptest.NewRecorder())
						request(c, strconv.Itoa(id))
					})
				}
				wg.Wait()
			}
			requireUpdateStatus := func(status int) {
				for id := 1; id <= requests; id++ {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					processor.UpdateEeSubscriptionProcedure(c, gpsi, strconv.Itoa(id), nil)
					require.Equal(t, status, c.Writer.Status(), "subscription %d", id)
				}
			}

			atOnce(func(c *gin.Context, _ string) {
				processor.CreateEeSubscriptionProcedure(c, ueIdentity, models.Udm_EvtExpos_EeSubscription{})
			})
			requireUpdateStatus(http.StatusNoContent)

			atOnce(func(c *gin.Context, subscriptionID string) {
				processor.UpdateEeSubscriptionProcedure(c, ueIdentity, subscriptionID, nil)
				processor.DeleteEeSubscriptionProcedure(c, ueIdentity, subscriptionID)
			})
			requireUpdateStatus(http.StatusNotFound)
		})
	}
}
