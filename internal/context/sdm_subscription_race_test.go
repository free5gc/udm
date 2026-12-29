package context

import (
	"strconv"
	"sync"
	"testing"

	"github.com/free5gc/openapi/models"
)

// NFs subscribe to the data of one UE at the same time (free5gc/free5gc#1590). Run with -race.
func TestConcurrentSdmSubscriptionsOfOneUe(t *testing.T) {
	ue := (&UDMContext{}).NewUdmUe("imsi-208930000000001")

	var wg sync.WaitGroup
	for id := range 1000 {
		wg.Go(func() {
			ue.CreateSubscriptiontoNotifChange(strconv.Itoa(id), &models.Udm_SDM_SdmSubscription{})
		})
	}
	wg.Wait()
}
