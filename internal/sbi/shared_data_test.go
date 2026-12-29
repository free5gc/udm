package sbi

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	"github.com/free5gc/udm/internal/sbi/consumer"
	"github.com/free5gc/udm/internal/sbi/processor"
)

func TestGetSharedDataProcedure(t *testing.T) {
	const (
		alpha = "00101-alpha"
		extra = "00101-alpha-extra"
	)

	tests := []struct {
		name      string
		query     string
		requested []string
		records   []models.Udm_SDM_SharedData
		wantCode  int
	}{
		{
			name:      "HandlerSingleID",
			query:     "shared-data-ids=" + alpha,
			requested: []string{alpha},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "HandlerCommaSeparated",
			query:     "shared-data-ids=" + alpha + "," + extra,
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: extra},
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "HandlerRepeatedParameters",
			query:     "shared-data-ids=" + alpha + "&shared-data-ids=" + extra,
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: extra},
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "HandlerMixedParameters",
			query:     "shared-data-ids=" + alpha + "," + extra + "&shared-data-ids=00101-beta",
			requested: []string{alpha, extra, "00101-beta"},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: "00101-beta"},
				{SharedDataId: extra},
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "HandlerMissingCommaSeparatedID",
			query:     "shared-data-ids=" + alpha + "," + extra,
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: alpha},
			},
			wantCode: http.StatusNotFound,
		},
		{
			name:      "HandlerMissingRepeatedID",
			query:     "shared-data-ids=" + alpha + "&shared-data-ids=" + extra,
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: alpha},
			},
			wantCode: http.StatusNotFound,
		},
		{
			name:      "ExactMatch",
			requested: []string{alpha},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "OverlappingIdentifiers",
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: extra},
				{SharedDataId: alpha},
			},
			wantCode: http.StatusOK,
		},
		{
			name:      "SubstringIsNotExactMatch",
			requested: []string{alpha},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: extra},
			},
			wantCode: http.StatusNotFound,
		},
		{
			name:      "PartialUDRResponse",
			requested: []string{alpha, extra},
			records: []models.Udm_SDM_SharedData{
				{SharedDataId: alpha},
			},
			wantCode: http.StatusNotFound,
		},
		{
			name:      "EmptyUDRResponse",
			requested: []string{alpha},
			records:   []models.Udm_SDM_SharedData{},
			wantCode:  http.StatusNotFound,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var peer *httptest.Server

			handler := http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")

					switch r.URL.Path {
					case "/nnrf-disc/v1/nf-instances":
						addr := peer.Listener.Addr().(*net.TCPAddr)
						result := models.Nrf_NFDisc_SearchResult{
							NfInstances: []models.Nrf_NFDisc_NFProfile{{
								NfInstanceId: "11111111-1111-4111-8111-111111111111",
								NfType:       models.Nrf_NFMgmt_NFType_UDR,
								NfServices: []models.Nrf_NFDisc_NFService{{
									ServiceName:     models.Nrf_NFMgmt_ServiceName_NUDR_DR,
									NfServiceStatus: models.Nrf_NFMgmt_NFServiceStatus_REGISTERED,
									Scheme:          models.UriScheme_HTTP,
									IpEndPoints: []models.Nrf_NFMgmt_IpEndPoint{{
										Ipv4Address: addr.IP.String(),
										Port:        int32(addr.Port),
									}},
								}},
							}},
						}
						if err := json.NewEncoder(w).Encode(result); err != nil {
							t.Error(err)
						}

					case "/nudr-dr/v2/subscription-data/shared-data":
						got := r.URL.Query().Get("shared-data-ids")
						want := strings.Join(tt.requested, ",")
						if got != want {
							t.Errorf("shared-data-ids = %q, want %q", got, want)
						}

						if err := json.NewEncoder(w).Encode(tt.records); err != nil {
							t.Error(err)
						}

					default:
						t.Errorf("unexpected request: %s", r.URL.Path)
						http.NotFound(w, r)
					}
				},
			)

			peer = httptest.NewServer(
				h2c.NewHandler(handler, &http2.Server{}),
			)
			t.Cleanup(peer.Close)

			testApp := &traceDataTestApp{
				udmCtx: &udm_context.UDMContext{
					NrfUri:         peer.URL,
					OAuth2Required: false,
				},
			}

			var err error
			testApp.consumer, err = consumer.NewConsumer(testApp)
			require.NoError(t, err)

			testApp.processor, err = processor.NewProcessor(testApp)
			require.NoError(t, err)

			var recorder *httptest.ResponseRecorder

			if tt.query != "" {
				server := &Server{ServerUdm: testApp}
				router := gin.New()
				router.GET("/nudm-sdm/v2/shared-data", server.HandleGetSharedData)

				recorder = httptest.NewRecorder()
				request := httptest.NewRequestWithContext(
					t.Context(),
					http.MethodGet,
					"/nudm-sdm/v2/shared-data?"+tt.query,
					nil,
				)
				router.ServeHTTP(recorder, request)
			} else {
				rec, c := newSDMTestContext(
					t, http.MethodGet, "/shared-data", "",
				)
				recorder = rec
				testApp.processor.GetSharedDataProcedure(
					c, tt.requested, "",
				)
			}

			require.Equal(t, tt.wantCode, recorder.Code,
				recorder.Body.String())

			if tt.wantCode == http.StatusNotFound {
				var problem models.ProblemDetails
				require.NoError(t, json.Unmarshal(
					recorder.Body.Bytes(), &problem,
				))
				require.Equal(t, int32(http.StatusNotFound), problem.Status)
				require.Equal(t, "DATA_NOT_FOUND", problem.Cause)
				require.Equal(t, "application/problem+json",
					recorder.Header().Get("Content-Type"))
				return
			}

			var records []models.Udm_SDM_SharedData
			require.NoError(t, json.Unmarshal(
				recorder.Body.Bytes(), &records,
			))

			var ids []string
			for _, record := range records {
				ids = append(ids, record.SharedDataId)
			}

			require.Equal(t, tt.requested, ids)
		})
	}
}
