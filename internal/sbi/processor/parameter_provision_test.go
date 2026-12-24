package processor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"sort"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/h2non/gock"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	"github.com/free5gc/udm/internal/sbi/consumer"
	mockapp "github.com/free5gc/udm/pkg/mockapp"
)

func newPPUpdateTestProcessor(t *testing.T, supi string) (*Processor, *udm_context.UdmUeContext) {
	t.Helper()

	ue := &udm_context.UdmUeContext{Supi: supi, UdrUri: "http://127.0.0.4:8000"}
	// The UDR client looks up the cached URI in the global UE pool.
	ctx := udm_context.GetSelf()
	old, exists := ctx.UdmUePool.Load(supi)
	ctx.UdmUePool.Store(supi, ue)
	t.Cleanup(func() {
		if exists {
			ctx.UdmUePool.Store(supi, old)
		} else {
			ctx.UdmUePool.Delete(supi)
		}
	})
	mockApp := mockapp.NewMockApp(gomock.NewController(t))
	mockApp.EXPECT().Context().Return(ctx).AnyTimes()
	testConsumer, err := consumer.NewConsumer(mockApp)
	require.NoError(t, err)
	mockApp.EXPECT().Consumer().Return(testConsumer).AnyTimes()
	p, err := NewProcessor(mockApp)
	require.NoError(t, err)
	return p, ue
}

func updateProcedureNoPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("UpdateProcedure panicked: %v\n%s", r, debug.Stack())
		}
	}()
	fn()
}

func TestUpdateProcedureHandlesNoContentFromUDR(t *testing.T) {
	const supi = "imsi-001010000000162"
	p, ue := newPPUpdateTestProcessor(t, supi)
	defer gock.Off()
	openapi.InterceptInnerHttp2Client(t, false)

	gock.New(ue.UdrUri).
		Patch("/nudr-dr/v2/subscription-data/" + supi + "/pp-data").
		Reply(http.StatusNoContent)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	updateProcedureNoPanic(t, func() {
		p.UpdateProcedure(c, models.Udm_PP_PpData{SupportedFeatures: "0"}, supi)
	})
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.True(t, gock.IsDone(), "expected a PATCH to UDR")
}

func TestUpdateProcedureForwardsPpDataAsPatchItems(t *testing.T) {
	const supi = "imsi-001010000000163"
	p, ue := newPPUpdateTestProcessor(t, supi)
	defer gock.Off()
	openapi.InterceptInnerHttp2Client(t, false)

	var forwarded []models.PatchItem
	gock.New(ue.UdrUri).
		Patch("/nudr-dr/v2/subscription-data/" + supi + "/pp-data").
		AddMatcher(func(r *http.Request, _ *gock.Request) (bool, error) {
			err := json.NewDecoder(r.Body).Decode(&forwarded)
			return err == nil, err
		}).
		Reply(http.StatusNoContent)

	request := models.Udm_PP_PpData{
		SupportedFeatures: "0",
		StnSr:             "0123456789",
		CommunicationCharacteristics: &models.Udm_PP_CommunicationCharacteristics{
			PpDlPacketCount: 3,
		},
	}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	updateProcedureNoPanic(t, func() {
		p.UpdateProcedure(c, request, supi)
	})
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusNoContent, recorder.Code, recorder.Body.String())
	require.True(t, gock.IsDone(), "expected a PATCH to UDR")

	byPath := make(map[string]models.PatchItem, len(forwarded))
	paths := make([]string, 0, len(forwarded))
	for _, item := range forwarded {
		byPath[item.Path] = item
		paths = append(paths, item.Path)
	}
	sort.Strings(paths)
	require.Equal(t, []string{"/communicationCharacteristics", "/stnSr", "/supportedFeatures"}, paths)
	for _, path := range paths {
		require.Equal(t, models.PatchOperation_ADD, byPath[path].Op, path)
	}
	require.Equal(t, "0", byPath["/supportedFeatures"].Value)
	require.Equal(t, "0123456789", byPath["/stnSr"].Value)
	require.Equal(t, map[string]any{"ppDlPacketCount": float64(3)}, byPath["/communicationCharacteristics"].Value)
}

func TestUpdateProcedureReturnsPatchResultFromUDR(t *testing.T) {
	const supi = "imsi-001010000000164"
	p, ue := newPPUpdateTestProcessor(t, supi)
	defer gock.Off()
	openapi.InterceptInnerHttp2Client(t, false)

	report := models.PatchResult{Report: []models.ReportItem{{Path: "/stnSr", Reason: "invalid value"}}}
	gock.New(ue.UdrUri).
		Patch("/nudr-dr/v2/subscription-data/" + supi + "/pp-data").
		Reply(http.StatusOK).
		JSON(report)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	updateProcedureNoPanic(t, func() {
		p.UpdateProcedure(c, models.Udm_PP_PpData{StnSr: "0123456789"}, supi)
	})
	c.Writer.WriteHeaderNow()
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	var got models.PatchResult
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &got))
	require.Equal(t, report, got)
	require.True(t, gock.IsDone(), "expected a PATCH to UDR")
}
