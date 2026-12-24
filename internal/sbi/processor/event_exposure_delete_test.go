package processor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	mockapp "github.com/free5gc/udm/pkg/mockapp"
	"github.com/free5gc/util/idgenerator"
)

func newEeTestProcessor(t *testing.T, ctx *udm_context.UDMContext) *Processor {
	t.Helper()
	mockApp := mockapp.NewMockApp(gomock.NewController(t))
	mockApp.EXPECT().Context().Return(ctx).AnyTimes()
	p, err := NewProcessor(mockApp)
	require.NoError(t, err)
	return p
}

func newEeTestContext(maxID int64) *udm_context.UDMContext {
	return &udm_context.UDMContext{EeSubscriptionIDGenerator: idgenerator.NewGenerator(1, maxID)}
}

func addEeTestUe(ctx *udm_context.UDMContext, supi, gpsi, groupID string) *udm_context.UdmUeContext {
	ue := &udm_context.UdmUeContext{Supi: supi, Gpsi: gpsi, ExternalGroupID: groupID}
	ue.Init()
	ctx.UdmUePool.Store(supi, ue)
	return ue
}

func deleteEe(p *Processor, ueIdentity, subscriptionID string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequestWithContext(context.Background(), http.MethodDelete, "/", nil)
	p.DeleteEeSubscriptionProcedure(c, ueIdentity, subscriptionID)
	c.Writer.WriteHeaderNow()
	return rec
}

// TS 29.503 5.5.2.3.2: a DELETE for an unknown subscription must not report 204
// and must not release an EE subscription ID that was never deleted.
func TestDeleteEeSubscriptionRejectsUnknownSubscription(t *testing.T) {
	ctx := newEeTestContext(2)
	ue := addEeTestUe(ctx, "imsi-208930000000001", "msisdn-12025550001", "")
	id1, err := ctx.EeSubscriptionIDGenerator.Allocate()
	require.NoError(t, err)
	id2, err := ctx.EeSubscriptionIDGenerator.Allocate()
	require.NoError(t, err)
	require.Equal(t, int64(1), id1)
	require.Equal(t, int64(2), id2)
	// Only subscription 1 was stored for this UE; 2 is unknown for it.
	ue.EeSubscriptions["1"] = &models.Udm_EvtExpos_EeSubscription{}
	p := newEeTestProcessor(t, ctx)

	rec := deleteEe(p, "msisdn-12025550001", "2")
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "SUBSCRIPTION_NOT_FOUND")
	// Both IDs must still be allocated: the rejected DELETE freed nothing.
	_, err = ctx.EeSubscriptionIDGenerator.Allocate()
	require.Error(t, err, "unknown subscription must not free its EE subscription ID")

	// Known subscription: 204 and the ID is released for reuse.
	rec = deleteEe(p, "msisdn-12025550001", "1")
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	require.Empty(t, rec.Body.String())
	require.NotContains(t, ue.EeSubscriptions, "1")
	reused, err := ctx.EeSubscriptionIDGenerator.Allocate()
	require.NoError(t, err)
	require.Equal(t, int64(1), reused)
}

func TestDeleteEeSubscriptionOtherIdentityScopes(t *testing.T) {
	t.Run("unknown GPSI", func(t *testing.T) {
		ctx := newEeTestContext(1)
		addEeTestUe(ctx, "imsi-208930000000002", "msisdn-12025550002", "")
		id, err := ctx.EeSubscriptionIDGenerator.Allocate()
		require.NoError(t, err)
		require.Equal(t, int64(1), id)
		p := newEeTestProcessor(t, ctx)
		rec := deleteEe(p, "msisdn-12025559999", "1")
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "SUBSCRIPTION_NOT_FOUND")
		_, err = ctx.EeSubscriptionIDGenerator.Allocate()
		require.Error(t, err)
	})

	t.Run("external group id", func(t *testing.T) {
		ctx := newEeTestContext(1)
		ue := addEeTestUe(ctx, "imsi-208930000000003", "", "extgroupid-1")
		id, err := ctx.EeSubscriptionIDGenerator.Allocate()
		require.NoError(t, err)
		require.Equal(t, int64(1), id)
		p := newEeTestProcessor(t, ctx)
		rec := deleteEe(p, "extgroupid-1", "1")
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		_, err = ctx.EeSubscriptionIDGenerator.Allocate()
		require.Error(t, err)
		ue.EeSubscriptions["1"] = &models.Udm_EvtExpos_EeSubscription{}
		rec = deleteEe(p, "extgroupid-1", "1")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.NotContains(t, ue.EeSubscriptions, "1")
		reused, err := ctx.EeSubscriptionIDGenerator.Allocate()
		require.NoError(t, err)
		require.Equal(t, int64(1), reused)
	})

	t.Run("anyUE", func(t *testing.T) {
		ctx := newEeTestContext(1)
		ue := addEeTestUe(ctx, "imsi-208930000000004", "", "")
		id, err := ctx.EeSubscriptionIDGenerator.Allocate()
		require.NoError(t, err)
		require.Equal(t, int64(1), id)
		p := newEeTestProcessor(t, ctx)
		rec := deleteEe(p, "anyUE", "1")
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		_, err = ctx.EeSubscriptionIDGenerator.Allocate()
		require.Error(t, err)
		ue.EeSubscriptions["1"] = &models.Udm_EvtExpos_EeSubscription{}
		rec = deleteEe(p, "anyUE", "1")
		require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
		require.NotContains(t, ue.EeSubscriptions, "1")
		reused, err := ctx.EeSubscriptionIDGenerator.Allocate()
		require.NoError(t, err)
		require.Equal(t, int64(1), reused)
	})

	t.Run("identity not covered by a supported scope", func(t *testing.T) {
		ctx := newEeTestContext(2)
		p := newEeTestProcessor(t, ctx)
		rec := deleteEe(p, "imsi-999999999999999", "1")
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), "SUBSCRIPTION_NOT_FOUND")
	})
}
