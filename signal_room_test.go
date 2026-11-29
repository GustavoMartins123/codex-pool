package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSignalRoomWithoutStoresServesEmptySeries(t *testing.T) {
	for name, room := range map[string]*signalRoom{
		"nil room":   nil,
		"no storage": newSignalRoom(newPoolState(nil, false), nil, nil, nil),
		"usage only": newSignalRoom(newPoolState(nil, false), testUsageStore(t), nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			room.serve(recorder, httptest.NewRequest(http.MethodGet, "/api/pool/signal", nil))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
			var response map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"economics", "model_daily", "quota_capacity"} {
				if rows, ok := response[field].([]any); !ok || len(rows) != 0 {
					t.Errorf("%s=%v: expected an empty array", field, response[field])
				}
			}
		})
	}
}

func TestSignalRoomRefreshPublishesQuotaSnapshot(t *testing.T) {
	var none *signalRoom
	none.refreshQuota()
	if !none.quotaSnapshot().updatedAt.IsZero() {
		t.Fatal("nil room has a quota snapshot")
	}

	withoutUsage := newSignalRoom(newPoolState(nil, false), nil, nil, nil)
	withoutUsage.refreshQuota()
	if !withoutUsage.quotaSnapshot().updatedAt.IsZero() {
		t.Fatal("room without a usage store published a quota snapshot")
	}

	room := newSignalRoom(newPoolState([]*Account{{ID: "a", Type: AccountTypeCodex, PlanType: "pro"}}, false), testUsageStore(t), nil, nil)
	if !room.quotaSnapshot().updatedAt.IsZero() {
		t.Fatal("quota snapshot published before the first refresh")
	}
	room.refreshQuota()
	if room.quotaSnapshot().updatedAt.IsZero() {
		t.Fatal("refresh did not publish a quota snapshot")
	}
}
