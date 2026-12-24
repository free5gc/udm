package processor

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/free5gc/openapi/models"
	udm_context "github.com/free5gc/udm/internal/context"
	"github.com/free5gc/util/milenage"
)

const sqnTestSupi = "imsi-208930000001467"

func requireSqnPatch(t *testing.T, items []fakePatchItem, storedSqn, newSqn string) {
	t.Helper()
	require.Len(t, items, 2)
	require.Equal(t, "test", items[0].Op)
	require.Equal(t, "/sequenceNumber/sqn", items[0].Path)
	require.JSONEq(t, `"`+storedSqn+`"`, string(items[0].Value))
	require.Equal(t, "replace", items[1].Op)
	require.Equal(t, "/sequenceNumber", items[1].Path)
	require.JSONEq(t, `{"sqn":"`+newSqn+`"}`, string(items[1].Value))
}

// requireNoVector checks that rec holds a ProblemDetails with status and no authentication vector.
func requireNoVector(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	require.Equal(t, status, rec.Code, rec.Body.String())
	var pd models.ProblemDetails
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pd))
	require.Equal(t, int32(status), pd.Status)
	require.NotContains(t, rec.Body.String(), "authenticationVector")
}

func generateOne(t *testing.T, udr *fakeAuthSubsUDR, call authCall) *httptest.ResponseRecorder {
	t.Helper()
	return generateAuthData(t, udr, call)[0]
}

func resyncCall(t *testing.T, sqnMs string) authCall {
	t.Helper()
	b := func(s string) []byte {
		v, err := hex.DecodeString(s)
		require.NoError(t, err)
		return v
	}
	const rand = "00112233445566778899aabbccddeeff"
	auts, err := milenage.GenerateAUTS(b(raceTestOpc), b(raceTestK), b(rand), b(sqnMs))
	require.NoError(t, err)
	call := newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"})
	call.req.ResynchronizationInfo = &models.Udm_UEAU_ResynchronizationInfo{Rand: rand, Auts: hex.EncodeToString(auts)}
	return call
}

func TestGenerateAuthDataProcedure_SqnUpdate(t *testing.T) {
	t.Run("no conflict", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		rec := generateOne(t, udr, newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}))

		require.Equal(t, raceTestSqn, vectorSqn(t, rec))
		require.Equal(t, "000000000024", udr.sqn[sqnTestSupi])
		require.Equal(t, 1, udr.gets)
		require.Len(t, udr.patches, 1)
		requireSqnPatch(t, udr.patches[0], raceTestSqn, "000000000024")
	})

	t.Run("first attempt conflicts", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		udr.changeAfterRead = func(n int) bool { return n == 1 }
		rec := generateOne(t, udr, newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}))

		// The other UDM wrote 24 after the first read; the retry reads 24 and writes 25.
		require.Equal(t, "000000000024", vectorSqn(t, rec))
		require.Equal(t, "000000000025", udr.sqn[sqnTestSupi])
		require.Equal(t, 2, udr.gets)
		require.Len(t, udr.patches, 2)
		requireSqnPatch(t, udr.patches[0], raceTestSqn, "000000000024")
		requireSqnPatch(t, udr.patches[1], "000000000024", "000000000025")
	})

	t.Run("every attempt conflicts", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		udr.changeAfterRead = func(int) bool { return true }
		rec := generateOne(t, udr, newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}))

		requireNoVector(t, rec, http.StatusServiceUnavailable)
		require.Equal(t, 3, udr.gets)
		require.Len(t, udr.patches, 3)
		// Only the other UDM's three writes happened.
		require.Equal(t, "000000000026", udr.sqn[sqnTestSupi])
	})

	t.Run("re-synchronization", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		rec := generateOne(t, udr, resyncCall(t, "000000000100"))

		// The SQN is SQNms + 33, and the stored SQN is tested as read.
		require.Equal(t, "000000000121", vectorSqn(t, rec))
		require.Equal(t, "000000000122", udr.sqn[sqnTestSupi])
		require.Len(t, udr.patches, 1)
		requireSqnPatch(t, udr.patches[0], raceTestSqn, "000000000122")
	})

	t.Run("re-synchronization conflicts", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		udr.changeAfterRead = func(int) bool { return true }
		rec := generateOne(t, udr, resyncCall(t, "000000000100"))

		requireNoVector(t, rec, http.StatusServiceUnavailable)
		require.Equal(t, 1, udr.gets)
		require.Len(t, udr.patches, 1)
	})

	t.Run("other patch failure is not retried", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		udr.rejectPatch = true
		rec := generateOne(t, udr, newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}))

		requireNoVector(t, rec, http.StatusForbidden)
		require.Equal(t, 1, udr.gets)
		require.Len(t, udr.patches, 1)
		require.Equal(t, raceTestSqn, udr.sqn[sqnTestSupi])
	})

	t.Run("short SQN is tested as stored", func(t *testing.T) {
		udr := newFakeAuthSubsUDR(t, 0, 0, sqnTestSupi)
		udr.sqn[sqnTestSupi] = "23"
		rec := generateOne(t, udr, newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}))

		require.Equal(t, raceTestSqn, vectorSqn(t, rec))
		require.Equal(t, "000000000024", udr.sqn[sqnTestSupi])
		require.Len(t, udr.patches, 1)
		requireSqnPatch(t, udr.patches[0], "23", "000000000024")
	})
}

// free5gc/free5gc#1463 across UDM instances: two UDMs, each with its own context and therefore its
// own per-SUPI lock, share one UDR. Both read the same SQN; the conditional update makes the
// later writer read again instead of overwriting.
func TestGenerateAuthDataProcedure_ConcurrentSeparateUdms(t *testing.T) {
	udr := newFakeAuthSubsUDR(t, 2, 2*time.Second, sqnTestSupi)
	recs := generateAuthData(t, udr,
		newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "1"}),
		newAuthCall(sqnTestSupi, &udm_context.UDMContext{NfId: "2"}))

	sqns := []string{vectorSqn(t, recs[0]), vectorSqn(t, recs[1])}
	require.True(t, udr.readTogether, "the two UDMs did not read the SQN at the same time")
	require.Equal(t, "000000000025", udr.sqn[sqnTestSupi])
	require.NotEqual(t, sqns[0], sqns[1])
	require.ElementsMatch(t, []string{raceTestSqn, "000000000024"}, sqns)
	require.Len(t, udr.patches, 3)
}
