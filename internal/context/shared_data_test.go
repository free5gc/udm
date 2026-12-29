package context

import (
	"reflect"
	"testing"

	"github.com/free5gc/openapi/models"
)

func TestObtainRequiredSharedData(t *testing.T) {
	alpha := models.Udm_SDM_SharedData{
		SharedDataId: "00101-alpha",
	}
	alphaExtra := models.Udm_SDM_SharedData{
		SharedDataId: "00101-alpha-extra",
	}

	tests := []struct {
		name      string
		requested []string
		response  []models.Udm_SDM_SharedData
		want      []models.Udm_SDM_SharedData
	}{
		{
			name:      "ExactMatch",
			requested: []string{"00101-alpha"},
			response:  []models.Udm_SDM_SharedData{alpha},
			want:      []models.Udm_SDM_SharedData{alpha},
		},
		{
			name:      "RejectSubstringMatch",
			requested: []string{"00101-alpha"},
			response:  []models.Udm_SDM_SharedData{alphaExtra},
			want:      []models.Udm_SDM_SharedData{},
		},
		{
			name:      "OverlappingIdentifiers",
			requested: []string{"00101-alpha", "00101-alpha-extra"},
			response:  []models.Udm_SDM_SharedData{alphaExtra, alpha},
			want:      []models.Udm_SDM_SharedData{alpha, alphaExtra},
		},
		{
			name:      "MissingIdentifier",
			requested: []string{"00101-alpha", "00101-missing"},
			response:  []models.Udm_SDM_SharedData{alpha},
			want:      []models.Udm_SDM_SharedData{alpha},
		},
		{
			name:      "EmptyUDRResponse",
			requested: []string{"00101-alpha"},
			response:  []models.Udm_SDM_SharedData{},
			want:      []models.Udm_SDM_SharedData{},
		},
		{
			name:      "PreserveRequestOrder",
			requested: []string{"00101-alpha-extra", "00101-alpha"},
			response:  []models.Udm_SDM_SharedData{alpha, alphaExtra},
			want:      []models.Udm_SDM_SharedData{alphaExtra, alpha},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ObtainRequiredSharedData(tt.requested, tt.response)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
