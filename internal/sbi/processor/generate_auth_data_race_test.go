package processor

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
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
// If readers > 1, it holds back each GET until `readers` GETs are in flight at the same time,
// or until `wait` has passed. Requests that read the SQN without excluding each other are thus
// made to read the same SQN. readTogether records whether that many GETs were ever in flight.
//
// PATCH honors a "test" on /sequenceNumber/sqn the way the UDR does: on mismatch nothing is
// written and the answer is 200 with a PatchResult.
type fakeAuthSubsUDR struct {
	t       *testing.T
	readers int
	wait    time.Duration
	// changeAfterRead, if set, is called after the n-th GET (counting from 1) has read the SQN.
	// If it returns true, the SQN is incremented before the GET is answered, as if another UDM
	// had written it in between.
	changeAfterRead func(n int) bool
	// rejectPatch makes PATCH answer with a PatchResult that is not about the SQN.
	rejectPatch bool

	mu           sync.Mutex
	sqn          map[string]string // SUPI to SQN
	inFlight     int
	readTogether bool
	allIn        chan struct{}
	gets         int
	patches      [][]fakePatchItem
}

type fakePatchItem struct {
	Op    string          `json:"op"`
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

func newFakeAuthSubsUDR(t *testing.T, readers int, wait time.Duration, supis ...string) *fakeAuthSubsUDR {
	u := &fakeAuthSubsUDR{t: t, readers: readers, wait: wait, sqn: map[string]string{}, allIn: make(chan struct{})}
	for _, supi := range supis {
		u.sqn[supi] = raceTestSqn
	}
	return u
}

// nextSqn returns sqn + 1 as 12 hex digits.
func nextSqn(t *testing.T, sqn string) string {
	t.Helper()
	n, ok := new(big.Int).SetString(sqn, 16)
	require.True(t, ok, sqn)
	return fmt.Sprintf("%012x", n.Add(n, big.NewInt(1)))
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
	u.gets++
	n := u.gets
	u.inFlight++
	if u.readers > 1 && u.inFlight == u.readers && !u.readTogether {
		u.readTogether = true
		close(u.allIn)
	}
	u.mu.Unlock()

	if u.readers > 1 {
		select {
		case <-u.allIn:
		case <-time.After(u.wait):
		}
	}

	u.mu.Lock()
	u.inFlight--
	if ok && u.changeAfterRead != nil && u.changeAfterRead(n) {
		u.sqn[supi] = nextSqn(u.t, u.sqn[supi])
	}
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

func (u *fakeAuthSubsUDR) patch(w http.ResponseWriter, r *http.Request, supi string) {
	var items []fakePatchItem
	if err := json.NewDecoder(r.Body).Decode(&items); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	u.mu.Lock()
	defer u.mu.Unlock()
	u.patches = append(u.patches, items)
	if u.rejectPatch {
		u.patchResult(w, "/sequenceNumber", "replacement rejected (failed operation index= 1)")
		return
	}
	newSqn := u.sqn[supi]
	for i, item := range items {
		switch {
		case item.Op == "test" && item.Path == "/sequenceNumber/sqn":
			var tested string
			if err := json.Unmarshal(item.Value, &tested); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if tested != newSqn {
				u.patchResult(w, item.Path, fmt.Sprintf("test operation failed (failed operation index= %d)", i))
				return
			}
		case item.Op == "replace" && item.Path == "/sequenceNumber":
			var seq models.Udr_DR_SequenceNumber
			if err := json.Unmarshal(item.Value, &seq); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			newSqn = seq.Sqn
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	}
	u.sqn[supi] = newSqn
	w.WriteHeader(http.StatusNoContent)
}

func (u *fakeAuthSubsUDR) patchResult(w http.ResponseWriter, path, reason string) {
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(models.PatchResult{Report: []models.ReportItem{{Path: path, Reason: reason}}})
	if err != nil {
		u.t.Errorf("encode patch result: %v", err)
	}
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

// authCall is one GenerateAuthData request, handled by the UDM whose context is udm.
type authCall struct {
	supi string
	udm  *udm_context.UDMContext
	req  models.Udm_UEAU_AuthenticationInfoRequest
}

func newAuthCall(supi string, udm *udm_context.UDMContext) authCall {
	return authCall{supi: supi, udm: udm, req: models.Udm_UEAU_AuthenticationInfoRequest{ServingNetworkName: "internet"}}
}

// generateAuthData sends all calls at once and returns their responses.
func generateAuthData(t *testing.T, udr *fakeAuthSubsUDR, calls ...authCall) []*httptest.ResponseRecorder {
	t.Helper()
	server := httptest.NewServer(h2c.NewHandler(udr, &http2.Server{}))
	defer server.Close()

	for _, call := range calls {
		ue := new(udm_context.UdmUeContext)
		ue.Init()
		ue.Supi = call.supi
		ue.UdrUri = server.URL
		udm_context.GetSelf().UdmUePool.Store(call.supi, ue)
		defer udm_context.GetSelf().UdmUePool.Delete(call.supi)
	}

	recorders := make([]*httptest.ResponseRecorder, len(calls))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, call := range calls {
		mockApp := mockapp.NewMockApp(gomock.NewController(t))
		testConsumer, err := consumer.NewConsumer(mockApp)
		require.NoError(t, err)
		testProcessor, err := NewProcessor(mockApp)
		require.NoError(t, err)
		mockApp.EXPECT().Consumer().Return(testConsumer).AnyTimes()
		mockApp.EXPECT().Context().Return(call.udm).AnyTimes()

		recorders[i] = httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorders[i])
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			testProcessor.GenerateAuthDataProcedure(c, call.req, call.supi)
		}()
	}
	close(start)
	wg.Wait()
	return recorders
}

// vectorSqn checks that rec holds an authentication vector and returns its SQN.
func vectorSqn(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var res models.Udm_UEAU_AuthenticationInfoResult
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
	require.NotNil(t, res.AuthenticationVector)
	return sqnFromVector(t, res.AuthenticationVector)
}

// generateAuthDataConcurrently sends one request per SUPI in supis, all at once and all to the
// same UDM, and returns the SQN of each returned vector.
func generateAuthDataConcurrently(t *testing.T, udr *fakeAuthSubsUDR, supis ...string) []string {
	t.Helper()
	udm := &udm_context.UDMContext{NfId: "1"}
	calls := make([]authCall, 0, len(supis))
	for _, supi := range supis {
		calls = append(calls, newAuthCall(supi, udm))
	}
	sqns := make([]string, 0, len(supis))
	for _, rec := range generateAuthData(t, udr, calls...) {
		sqns = append(sqns, vectorSqn(t, rec))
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
