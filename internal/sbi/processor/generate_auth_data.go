package processor

import (
	"context"
	cryptoRand "crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/rand"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/free5gc/openapi"
	"github.com/free5gc/openapi/models"
	Nudr_DataRepository "github.com/free5gc/openapi/udr/DR"
	"github.com/free5gc/udm/internal/logger"
	"github.com/free5gc/udm/pkg/suci"
	"github.com/free5gc/util/metrics/sbi"
	"github.com/free5gc/util/milenage"
	"github.com/free5gc/util/ueauth"
)

const (
	SqnMAx    int64 = 0xFFFFFFFFFFFF
	ind       int64 = 32
	keyStrLen int   = 32
	opStrLen  int   = 32
	opcStrLen int   = 32
)

const (
	authenticationRejected string = "AUTHENTICATION_REJECTED"
	resyncAMF              string = "0000"
)

func (p *Processor) aucSQN(opc, k, auts, rand []byte) ([]byte, []byte, error) {
	// Use ValidateAUTS to verify AUTS and extract SQNms
	// This function internally:
	// 1. Uses AK* (f5*) to de-conceal SQNms from AUTS
	// 2. Computes MAC-S with AMF=0x0000 and verifies it
	SQNms, err := milenage.ValidateAUTS(opc, k, rand, auts)
	if err != nil {
		logger.UeauLog.Errorln("aucSQN ValidateAUTS err:", err)
		return nil, nil, err
	}

	logger.UeauLog.Tracef("aucSQN: SQNms=[%x]\n", SQNms)

	// Extract MAC-S from AUTS for logging (optional)
	macS := auts[6:14]
	logger.UeauLog.Tracef("aucSQN: macS=[%x]\n", macS)

	return SQNms, macS, err
}

func (p *Processor) strictHex(ss string, n int) string {
	l := len(ss)
	if l < n {
		return strings.Repeat("0", n-l) + ss
	} else {
		return ss[l-n : l]
	}
}

func (p *Processor) ConfirmAuthDataProcedure(c *gin.Context,
	authEvent models.Udm_UEAU_AuthEvent,
	supi string,
) {
	ctx, pd, err := p.Context().GetTokenCtx(models.Nrf_NFMgmt_ServiceName_NUDR_DR, models.Nrf_NFMgmt_NFType_UDR)
	if err != nil {
		logger.UeauLog.Errorf("ConfirmAuthDataProcedure: failed to obtain nudr-dr token: %v", err)
		if pd == nil {
			pd = openapi.ProblemDetailsSystemFailure(err.Error())
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, pd.Cause)
		c.JSON(int(pd.Status), pd)
		return
	}
	var createAuthStatusRequest Nudr_DataRepository.CreateAuthenticationStatusRequest
	createAuthStatusRequest.RequestBody = &authEvent
	createAuthStatusRequest.UeId = &supi

	client, err := p.Consumer().CreateUDMClientToUDR(supi)
	if err != nil {
		problemDetails := openapi.ProblemDetailsSystemFailure(err.Error())
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	_, err = client.AuthenticationStatusDocumentApi.CreateAuthenticationStatus(
		ctx, &createAuthStatusRequest)
	if err != nil {
		apiError, ok := err.(openapi.GenericOpenAPIError)
		if ok {
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, http.StatusText(apiError.ErrorStatus))
			c.Data(apiError.ErrorStatus, "application/json", apiError.RawBody)
			return
		}
		logger.UeauLog.Errorln("ConfirmAuth err:", err.Error())
		problemDetails := openapi.ProblemDetailsSystemFailure(err.Error())
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	// AuthEvent in response body is optional
	c.JSON(http.StatusCreated, gin.H{})
}

func (p *Processor) GenerateAuthDataProcedure(
	c *gin.Context,
	authInfoRequest models.Udm_UEAU_AuthenticationInfoRequest,
	supiOrSuci string,
) {
	ctx, pd, err := p.Context().GetTokenCtx(models.Nrf_NFMgmt_ServiceName_NUDR_DR, models.Nrf_NFMgmt_NFType_UDR)
	if err != nil {
		logger.UeauLog.Errorf("GenerateAuthDataProcedure: failed to obtain nudr-dr token: %v", err)
		if pd == nil {
			pd = openapi.ProblemDetailsSystemFailure(err.Error())
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, pd.Cause)
		c.JSON(int(pd.Status), pd)
		return
	}
	logger.UeauLog.Traceln("In GenerateAuthDataProcedure")

	response := &models.Udm_UEAU_AuthenticationInfoResult{}
	rand.New(rand.NewSource(time.Now().UnixNano()))
	supi, err := suci.ToSupi(supiOrSuci, p.Context().SuciProfiles)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}

		logger.UeauLog.Errorln("suciToSupi error: ", err.Error())
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	logger.UeauLog.Tracef("supi conversion => [%s]", supi)

	client, err := p.Consumer().CreateUDMClientToUDR(supi)
	if err != nil {
		problemDetails := openapi.ProblemDetailsSystemFailure(err.Error())
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}
	// Hold the lock from reading the SQN until the incremented SQN is written back, so that
	// concurrent requests for the same SUPI neither lose an increment nor share an SQN.
	// This only covers requests handled by this UDM instance.
	unlock := p.Context().LockAuthSqn(supi)
	defer unlock()

	var queryAuthSubsDataRequest Nudr_DataRepository.QueryAuthSubsDataRequest
	queryAuthSubsDataRequest.UeId = &supi

	authSubs, err := client.AuthenticationDataDocumentApi.QueryAuthSubsData(ctx, &queryAuthSubsDataRequest)
	if err != nil {
		logger.ProcLog.Errorf("Error on QueryAuthSubsData: %+v", err)
		apiError, ok := err.(openapi.GenericOpenAPIError)
		if ok {
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, http.StatusText(apiError.ErrorStatus))
			c.Data(apiError.ErrorStatus, "application/json", apiError.RawBody)
			switch apiError.ErrorStatus {
			case http.StatusNotFound:
				logger.UeauLog.Warnf("Return from UDR QueryAuthSubsData error")
			default:
				logger.UeauLog.Errorln("Return from UDR QueryAuthSubsData error")
			}
			return
		}
		problemDetails := openapi.ProblemDetailsSystemFailure(err.Error())
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}
	if authSubs == nil || authSubs.Udr_DR_AuthenticationSubscription == nil {
		problemDetails := openapi.ProblemDetailsSystemFailure("UDR returned an empty authentication subscription")
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}
	authSubscription := authSubs.Udr_DR_AuthenticationSubscription

	/*
		K, RAND, CK, IK: 128 bits (16 bytes) (hex len = 32)
		SQN, AK: 48 bits (6 bytes) (hex len = 12) TS33.102 - 6.3.2
		AMF: 16 bits (2 bytes) (hex len = 4) TS33.102 - Annex H
	*/

	hasOPC := false
	var kStr, opcStr string
	var k, op, opc []byte
	if authSubscription.EncPermanentKey != "" {
		kStr = authSubscription.EncPermanentKey
		if len(kStr) == keyStrLen {
			k, err = hex.DecodeString(kStr)
			if err != nil {
				logger.UeauLog.Errorln("err:", err)
			}
		} else {
			problemDetails := &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  authenticationRejected,
				Detail: "len(kStr) != keyStrLen",
			}

			logger.UeauLog.Errorln("kStr length is ", len(kStr))
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
			c.JSON(int(problemDetails.Status), problemDetails)
			return
		}
	} else {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: "EncPermanentKey == ''",
		}

		logger.UeauLog.Errorln("Nil PermanentKey")
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	if authSubscription.EncOpcKey != "" {
		opcStr = authSubscription.EncOpcKey
		if len(opcStr) == opcStrLen {
			opc, err = hex.DecodeString(opcStr)
			if err != nil {
				logger.UeauLog.Errorln("err:", err)
			} else {
				hasOPC = true
			}
		} else {
			logger.UeauLog.Errorln("opcStr length is ", len(opcStr))
		}
	} else {
		logger.UeauLog.Infoln("Nil Opc")
	}

	if !hasOPC {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
		}
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	if authSubscription.SequenceNumber == nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: "SequenceNumber is missing",
		}
		logger.UeauLog.Errorln("Nil SequenceNumber")
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	sqnStr := p.strictHex(authSubscription.SequenceNumber.Sqn, 12)
	logger.UeauLog.Traceln("sqnStr", sqnStr)
	sqn, err := hex.DecodeString(sqnStr)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}

		logger.UeauLog.Errorln("err:", err)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	logger.UeauLog.Tracef("K=[%x], sqn=[%x], OP=[%x], OPC=[%x]", k, sqn, op, opc)

	RAND := make([]byte, 16)
	_, err = cryptoRand.Read(RAND)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}

		logger.UeauLog.Errorln("err:", err)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	amfStr := p.strictHex(authSubscription.AuthenticationManagementField, 4)
	logger.UeauLog.Traceln("amfStr", amfStr)
	AMF, err := hex.DecodeString(amfStr)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}

		logger.UeauLog.Errorln("err:", err)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	logger.UeauLog.Tracef("RAND=[%x], AMF=[%x]", RAND, AMF)

	// re-synchronization
	if authInfoRequest.ResynchronizationInfo != nil {
		logger.UeauLog.Infof("Authentication re-synchronization")

		Auts, deCodeErr := hex.DecodeString(authInfoRequest.ResynchronizationInfo.Auts)
		if deCodeErr != nil {
			problemDetails := &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  authenticationRejected,
				Detail: deCodeErr.Error(),
			}

			logger.UeauLog.Errorln("err:", deCodeErr)
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
			c.JSON(int(problemDetails.Status), problemDetails)
			return
		}

		randHex, deCodeErr := hex.DecodeString(authInfoRequest.ResynchronizationInfo.Rand)
		if deCodeErr != nil {
			problemDetails := &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  authenticationRejected,
				Detail: deCodeErr.Error(),
			}

			logger.UeauLog.Errorln("err:", deCodeErr)
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
			c.JSON(int(problemDetails.Status), problemDetails)
			return
		}

		SQNms, macS, err := p.aucSQN(opc, k, Auts, randHex)
		if err != nil {
			logger.UeauLog.Errorln("aucSQN error:", err)
			problemDetails := &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  authenticationRejected,
				Detail: err.Error(),
			}
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
			c.JSON(int(problemDetails.Status), problemDetails)
			return
		}

		if reflect.DeepEqual(macS, Auts[6:]) {
			_, err = cryptoRand.Read(RAND)
			if err != nil {
				problemDetails := &models.ProblemDetails{
					Status: http.StatusForbidden,
					Cause:  authenticationRejected,
					Detail: err.Error(),
				}

				logger.UeauLog.Errorln("err:", err)
				c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
				c.JSON(int(problemDetails.Status), problemDetails)
				return
			}

			// increment sqn authSubs.SequenceNumber
			bigSQN := big.NewInt(0)
			sqnStr = hex.EncodeToString(SQNms)
			logger.UeauLog.Tracef("SQNstr=[%s]", sqnStr)
			bigSQN.SetString(sqnStr, 16)

			bigInc := big.NewInt(ind + 1)

			bigP := big.NewInt(SqnMAx)
			bigSQN = bigInc.Add(bigSQN, bigInc)
			bigSQN = bigSQN.Mod(bigSQN, bigP)
			sqnStr = fmt.Sprintf("%x", bigSQN)
			sqnStr = p.strictHex(sqnStr, 12)
		} else {
			logger.UeauLog.Errorf("Re-Sync MAC failed for UE with identity supiOrSuci=[%s], resolvedSupi=[%s]", supiOrSuci, supi)
			logger.UeauLog.Errorln("MACS ", macS)
			logger.UeauLog.Errorln("Auts[6:] ", Auts[6:])
			logger.UeauLog.Errorln("Sqn ", SQNms)
			problemDetails := &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  "modification is rejected",
			}
			c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
			c.JSON(int(problemDetails.Status), problemDetails)
			return
		}
	}

	// increment sqn and write it back; sqnStr becomes the SQN read by the successful attempt
	sqnStr, problemDetails := p.updateSqn(ctx, client, supi, authSubscription.SequenceNumber.Sqn, sqnStr,
		authInfoRequest.ResynchronizationInfo != nil)
	if problemDetails != nil {
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	sqn, err = hex.DecodeString(sqnStr)
	if err != nil {
		problemDetails := &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}

		logger.UeauLog.Errorln("err:", err)
		c.Set(sbi.IN_PB_DETAILS_CTX_STR, problemDetails.Cause)
		c.JSON(int(problemDetails.Status), problemDetails)
		return
	}

	// Run milenage
	IK, CK, RES, AUTN, err := milenage.GenerateAKAParameters(opc, k, RAND, sqn, AMF)
	if err != nil {
		logger.UeauLog.Errorln("milenage GenerateAKAParameters err:", err)
	}
	logger.UeauLog.Tracef("milenage RES=[%s]", hex.EncodeToString(RES))
	logger.UeauLog.Tracef("AUTN=[%x]", AUTN)

	SQNxorAK := AUTN[0:6]
	logger.UeauLog.Tracef("SQN xor AK=[%x]", SQNxorAK)

	var av models.Udm_UEAU_AuthenticationVector
	if authSubscription.AuthenticationMethod == models.Udr_DR_AuthMethod_5_G_AKA {
		response.AuthType = models.Udm_UEAU_AuthType_5_G_AKA

		// derive XRES*
		key := append(CK, IK...)
		FC := ueauth.FC_FOR_RES_STAR_XRES_STAR_DERIVATION
		P0 := []byte(authInfoRequest.ServingNetworkName)
		P1 := RAND
		P2 := RES

		kdfValForXresStar, err := ueauth.GetKDFValue(
			key, FC, P0, ueauth.KDFLen(P0), P1, ueauth.KDFLen(P1), P2, ueauth.KDFLen(P2))
		if err != nil {
			logger.UeauLog.Errorf("Get kdfValForXresStar err: %+v", err)
		}
		xresStar := kdfValForXresStar[len(kdfValForXresStar)/2:]
		logger.UeauLog.Tracef("xresStar=[%x]", xresStar)

		// derive Kausf
		FC = ueauth.FC_FOR_KAUSF_DERIVATION
		P0 = []byte(authInfoRequest.ServingNetworkName)
		P1 = SQNxorAK
		kdfValForKausf, err := ueauth.GetKDFValue(key, FC, P0, ueauth.KDFLen(P0), P1, ueauth.KDFLen(P1))
		if err != nil {
			logger.UeauLog.Errorf("Get kdfValForKausf err: %+v", err)
		}
		logger.UeauLog.Tracef("Kausf=[%x]", kdfValForKausf)

		// Fill in rand, xresStar, autn, kausf
		av.Rand = hex.EncodeToString(RAND)
		av.XresStar = hex.EncodeToString(xresStar)
		av.Autn = hex.EncodeToString(AUTN)
		av.Kausf = hex.EncodeToString(kdfValForKausf)
		av.AvType = models.Udm_UEAU_AvType_5_G_HE_AKA
	} else { // EAP-AKA'
		response.AuthType = models.Udm_UEAU_AuthType_EAP_AKA_PRIME
		// derive CK' and IK'
		key := append(CK, IK...)
		FC := ueauth.FC_FOR_CK_PRIME_IK_PRIME_DERIVATION
		P0 := []byte(authInfoRequest.ServingNetworkName)
		P1 := SQNxorAK
		kdfVal, err := ueauth.GetKDFValue(key, FC, P0, ueauth.KDFLen(P0), P1, ueauth.KDFLen(P1))
		if err != nil {
			logger.UeauLog.Errorf("Get kdfVal err: %+v", err)
		}
		logger.UeauLog.Tracef("kdfVal=[%x] (len=%d)", kdfVal, len(kdfVal))

		// For TS 35.208 test set 19 & RFC 5448 test vector 1
		// CK': 0093 962d 0dd8 4aa5 684b 045c 9edf fa04
		// IK': ccfc 230c a74f cc96 c0a5 d611 64f5 a76

		ckPrime := kdfVal[:len(kdfVal)/2]
		ikPrime := kdfVal[len(kdfVal)/2:]
		logger.UeauLog.Tracef("ckPrime=[%x], kPrime=[%x]", ckPrime, ikPrime)

		// Fill in rand, xres, autn, ckPrime, ikPrime
		av.Rand = hex.EncodeToString(RAND)
		av.Xres = hex.EncodeToString(RES)
		av.Autn = hex.EncodeToString(AUTN)
		av.CkPrime = hex.EncodeToString(ckPrime)
		av.IkPrime = hex.EncodeToString(ikPrime)
		av.AvType = models.Udm_UEAU_AvType_EAP_AKA_PRIME
	}

	response.AuthenticationVector = &av
	response.Supi = supi
	c.JSON(http.StatusOK, response)
}

// sqnUpdateAttempts is how many times the SQN is read, incremented and conditionally written
// before GenerateAuthData gives up (free5gc/free5gc#1463).
const sqnUpdateAttempts = 3

type sqnUpdateResult int

const (
	sqnUpdated sqnUpdateResult = iota
	sqnConflict
	sqnUpdateFailed
)

// incrementSqn returns sqnStr + 1 as 12 hex digits.
func (p *Processor) incrementSqn(sqnStr string) string {
	bigSQN := big.NewInt(0)
	bigSQN.SetString(sqnStr, 16)

	bigInc := big.NewInt(1)
	bigSQN = bigInc.Add(bigSQN, bigInc)

	SQNheStr := fmt.Sprintf("%x", bigSQN)
	return p.strictHex(SQNheStr, 12)
}

// sqnPatch writes newSqn only if the UDR still stores storedSqn. storedSqn must be the string
// exactly as read from the UDR, or the test never matches a differently formatted value.
func sqnPatch(storedSqn, newSqn string) []models.PatchItem {
	return []models.PatchItem{
		{
			Op:    models.PatchOperation_TEST,
			Path:  "/sequenceNumber/sqn",
			Value: storedSqn,
		},
		{
			Op:   models.PatchOperation_REPLACE,
			Path: "/sequenceNumber",
			Value: models.Udr_DR_SequenceNumber{
				Sqn: newSqn,
			},
		},
	}
}

// modifySqn conditionally replaces storedSqn with newSqn in the UDR.
// The UDR answers a failed test with 200 and a PatchResult rather than an error.
func (p *Processor) modifySqn(
	ctx context.Context, client *Nudr_DataRepository.APIClient, supi, storedSqn, newSqn string,
) (sqnUpdateResult, error) {
	patchItemArray := sqnPatch(storedSqn, newSqn)
	logger.ProcLog.Infoln("ModifyAuthenticationSubscriptionRequest: ", patchItemArray)

	var modifyAuthenticationSubscriptionRequest Nudr_DataRepository.ModifyAuthenticationSubscriptionRequest
	modifyAuthenticationSubscriptionRequest.UeId = &supi
	modifyAuthenticationSubscriptionRequest.RequestBody = patchItemArray
	rsp, err := client.AuthenticationSubscriptionDocumentApi.ModifyAuthenticationSubscription(
		ctx, &modifyAuthenticationSubscriptionRequest)
	if err != nil {
		return sqnUpdateFailed, err
	}
	if rsp == nil || rsp.PatchResult == nil {
		return sqnUpdated, nil
	}
	for _, item := range rsp.PatchResult.Report {
		if item.Path == "/sequenceNumber/sqn" {
			return sqnConflict, nil
		}
	}
	return sqnUpdateFailed, fmt.Errorf("UDR did not apply the patch: %+v", rsp.PatchResult.Report)
}

// queryStoredSqn reads the SQN again after a conflict. It returns the stored string as is,
// and the SQN in the 12-digit form used for the vector.
func (p *Processor) queryStoredSqn(
	ctx context.Context, client *Nudr_DataRepository.APIClient, supi string,
) (storedSqn, sqnStr string, problemDetails *models.ProblemDetails) {
	var queryAuthSubsDataRequest Nudr_DataRepository.QueryAuthSubsDataRequest
	queryAuthSubsDataRequest.UeId = &supi
	authSubs, err := client.AuthenticationDataDocumentApi.QueryAuthSubsData(ctx, &queryAuthSubsDataRequest)
	if err != nil {
		logger.ProcLog.Errorf("Error on QueryAuthSubsData: %+v", err)
		return "", "", openapi.ProblemDetailsSystemFailure(err.Error())
	}
	if authSubs == nil || authSubs.Udr_DR_AuthenticationSubscription == nil {
		return "", "", openapi.ProblemDetailsSystemFailure("UDR returned an empty authentication subscription")
	}
	if authSubs.Udr_DR_AuthenticationSubscription.SequenceNumber == nil {
		logger.UeauLog.Errorln("Nil SequenceNumber")
		return "", "", &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: "SequenceNumber is missing",
		}
	}
	storedSqn = authSubs.Udr_DR_AuthenticationSubscription.SequenceNumber.Sqn
	sqnStr = p.strictHex(storedSqn, 12)
	if _, err = hex.DecodeString(sqnStr); err != nil {
		logger.UeauLog.Errorln("err:", err)
		return "", "", &models.ProblemDetails{
			Status: http.StatusForbidden,
			Cause:  authenticationRejected,
			Detail: err.Error(),
		}
	}
	return storedSqn, sqnStr, nil
}

// updateSqn writes sqnStr + 1 to the UDR on condition that it still stores storedSqn, and returns
// the SQN to put in the vector: sqnStr, or the SQN read again by the attempt that succeeded.
// If another UDM changed the SQN in between, a normal request starts over by reading it again,
// sqnUpdateAttempts times in all. A re-synchronization is not retried: its SQN comes from the
// AUTS, so another attempt would produce the same SQN. Both cases end in 503, not 403, so that
// the AUSF does not take them for a rejected authentication.
func (p *Processor) updateSqn(
	ctx context.Context, client *Nudr_DataRepository.APIClient, supi, storedSqn, sqnStr string, resync bool,
) (string, *models.ProblemDetails) {
	for attempt := 1; ; attempt++ {
		result, err := p.modifySqn(ctx, client, supi, storedSqn, p.incrementSqn(sqnStr))
		switch result {
		case sqnUpdated:
			return sqnStr, nil
		case sqnUpdateFailed:
			logger.UeauLog.Errorln("update sqn error:", err)
			return "", &models.ProblemDetails{
				Status: http.StatusForbidden,
				Cause:  "modification is rejected ",
				Detail: err.Error(),
			}
		}

		logger.UeauLog.Warnf("SQN of %s changed during attempt %d/%d", supi, attempt, sqnUpdateAttempts)
		if resync || attempt == sqnUpdateAttempts {
			detail := fmt.Sprintf("SQN was changed concurrently in %d attempts", attempt)
			if resync {
				detail = "SQN was changed concurrently during re-synchronization"
			}
			return "", &models.ProblemDetails{
				Title:  "SQN update conflict",
				Status: http.StatusServiceUnavailable,
				Detail: detail,
			}
		}

		var problemDetails *models.ProblemDetails
		if storedSqn, sqnStr, problemDetails = p.queryStoredSqn(ctx, client, supi); problemDetails != nil {
			return "", problemDetails
		}
	}
}
