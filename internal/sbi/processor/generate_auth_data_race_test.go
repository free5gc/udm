package processor

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	"github.com/free5gc/udm/internal/sbi/consumer"
	mockapp "github.com/free5gc/udm/pkg/mockapp"
	"github.com/free5gc/util/milenage"
)

const (
	raceTestK   = "8baf473f2f8fd09487cccbd7097c6862"
	raceTestOpc = "8e27b6af0e692e750f32667a3b14605d"
	raceTestSqn = "000000000023"
)

// fakeAuthSubsUDR is a stateful UDR holding one authentication subscription per SUPI.
//
// It holds back each GET until `readers` GETs are in flight at the same time, or until
// `wait` has passed. Requests that read the SQN without excluding each other are thus made
// to read the same SQN. readTogether records whether that many GETs were ever in flight.
type fakeAuthSubsUDR struct {
	t       *testing.T
	readers int
	wait    time.Duration

	mu           sync.Mutex
	sqn          map[string]string // SUPI to SQN
	inFlight     int
	readTogether bool
	allIn        chan struct{}
}

func newFakeAuthSubsUDR(t *testing.T, readers int, wait time.Duration, supis ...string) *fakeAuthSubsUDR {
	u := &fakeAuthSubsUDR{t: t, readers: readers, wait: wait, sqn: map[string]string{}, allIn: make(chan struct{})}
	for _, supi := range supis {
		u.sqn[supi] = raceTestSqn
	}
	return u
}

func (u *fakeAuthSubsUDR) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// /nudr-dr/v2/subscription-data/{ueId}/authentication-data/authentication-subscription
	parts := strings.Split(r.URL.Path, "/")
	if len(parts) < 5 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	supi := parts[4]
	switch r.Method {
	case http.MethodGet:
		u.get(w, supi)
	case http.MethodPatch:
		u.patch(w, r, supi)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (u *fakeAuthSubsUDR) get(w http.ResponseWriter, supi string) {
	u.mu.Lock()
	sqn, ok := u.sqn[supi]
	u.inFlight++
	if u.inFlight == u.readers && !u.readTogether {
		u.readTogether = true
		close(u.allIn)
	}
	u.mu.Unlock()

	select {
	case <-u.allIn:
	case <-time.After(u.wait):
	}

	u.mu.Lock()
	u.inFlight--
	u.mu.Unlock()

	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(models.Udr_DR_AuthenticationSubscription{
		AuthenticationMethod:          models.Udr_DR_AuthMethod_5_G_AKA,
		EncPermanentKey:               raceTestK,
		SequenceNumber:                &models.Udr_DR_SequenceNumber{Sqn: sqn},
		AuthenticationManagementField: "8000",
		EncOpcKey:                     raceTestOpc,
	})
	if err != nil {
		u.t.Errorf("encode authentication subscription: %v", err)
	}
}

// patch applies the "replace /sequenceNumber" that GenerateAuthData sends.
func (u *fakeAuthSubsUDR) patch(w http.ResponseWriter, r *http.Request, supi string) {
	var items []struct {
		Op    string                       `json:"op"`
		Path  string                       `json:"path"`
		Value models.Udr_DR_SequenceNumber `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&items); err != nil || len(items) != 1 ||
		items[0].Op != "replace" || items[0].Path != "/sequenceNumber" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	u.mu.Lock()
	u.sqn[supi] = items[0].Value.Sqn
	u.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// sqnFromVector recovers the SQN that the UE would extract from the vector's AUTN.
func sqnFromVector(t *testing.T, av *models.Udm_UEAU_AuthenticationVector) string {
	t.Helper()
	raw := make([][]byte, 0, 4)
	for _, s := range []string{raceTestOpc, raceTestK, av.Rand, av.Autn} {
		b, err := hex.DecodeString(s)
		require.NoError(t, err)
		raw = append(raw, b)
	}
	// Only the SQN is needed.
	sqn, _, _, _, _, err := milenage.GenerateKeysWithAUTN(raw[0], raw[1], raw[2], raw[3]) //nolint:dogsled
	require.NoError(t, err)
	return hex.EncodeToString(sqn)
}

// generateAuthDataConcurrently sends one GenerateAuthData request per SUPI in supis, all at once,
// and returns the SQN of each returned vector.
func generateAuthDataConcurrently(t *testing.T, udr *fakeAuthSubsUDR, supis ...string) []string {
	t.Helper()
	server := httptest.NewServer(h2c.NewHandler(udr, &http2.Server{}))
	defer server.Close()

	mockApp := mockapp.NewMockApp(gomock.NewController(t))
	testConsumer, err := consumer.NewConsumer(mockApp)
	require.NoError(t, err)
	testProcessor, err := NewProcessor(mockApp)
	require.NoError(t, err)
	mockApp.EXPECT().Consumer().Return(testConsumer).AnyTimes()
	mockApp.EXPECT().Context().Return(&udm_context.UDMContext{NfId: "1"}).AnyTimes()

	for _, supi := range supis {
		ue := new(udm_context.UdmUeContext)
		ue.Init()
		ue.Supi = supi
		ue.UdrUri = server.URL
		udm_context.GetSelf().UdmUePool.Store(supi, ue)
		defer udm_context.GetSelf().UdmUePool.Delete(supi)
	}

	recorders := make([]*httptest.ResponseRecorder, len(supis))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, supi := range supis {
		recorders[i] = httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorders[i])
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			testProcessor.GenerateAuthDataProcedure(c,
				models.Udm_UEAU_AuthenticationInfoRequest{ServingNetworkName: "internet"}, supi)
		}()
	}
	close(start)
	wg.Wait()

	sqns := make([]string, 0, len(supis))
	for _, rec := range recorders {
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var res models.Udm_UEAU_AuthenticationInfoResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		require.NotNil(t, res.AuthenticationVector)
		sqns = append(sqns, sqnFromVector(t, res.AuthenticationVector))
	}
	return sqns
}

// free5gc/free5gc#1463: concurrent GenerateAuthData requests for one SUPI must neither lose an
// SQN increment nor issue two vectors with the same SQN.
func TestGenerateAuthDataProcedure_ConcurrentSameSupi(t *testing.T) {
	const supi = "imsi-208930000001463"
	// Without serialization both requests read the SQN together; with it the first one waits
	// out `wait` alone before the second one may read.
	udr := newFakeAuthSubsUDR(t, 2, 300*time.Millisecond, supi)

	sqns := generateAuthDataConcurrently(t, udr, supi, supi)

	udr.mu.Lock()
	defer udr.mu.Unlock()
	// assert-style checks so that every symptom is reported.
	if udr.sqn[supi] != "000000000025" {
		t.Errorf("lost SQN increment: UDR stores %s, want 000000000025", udr.sqn[supi])
	}
	if sqns[0] == sqns[1] {
		t.Errorf("two authentication vectors were issued with the same SQN %s", sqns[0])
	}
	if udr.readTogether {
		t.Error("both requests read the SQN at the same time")
	}
}

// The lock is per SUPI: requests for different SUPIs must not wait for each other.
func TestGenerateAuthDataProcedure_ConcurrentDifferentSupis(t *testing.T) {
	supis := []string{"imsi-208930000001465", "imsi-208930000001466"}
	// If the requests were serialized, the first GET would wait the full 5 seconds.
	udr := newFakeAuthSubsUDR(t, len(supis), 5*time.Second, supis...)

	begin := time.Now()
	sqns := generateAuthDataConcurrently(t, udr, supis...)
	elapsed := time.Since(begin)

	udr.mu.Lock()
	defer udr.mu.Unlock()
	require.True(t, udr.readTogether, "requests for different SUPIs did not read concurrently (took %v)", elapsed)
	for i, supi := range supis {
		require.Equal(t, raceTestSqn, sqns[i], supi)
		require.Equal(t, "000000000024", udr.sqn[supi], supi)
	}
}
