package zigbee2mqtt

import "testing"

// Payloads below are what Zigbee2MQTT 2.6 publishes on bridge/response/device/ota_update/check.

func TestParseOTAResponseSuccess(t *testing.T) {
	otaTransactions.Store("sumika-ota-1", "lamp")
	event, err := parseOTAResponse(
		"zb2m-sumika/bridge/response/device/ota_update/check",
		[]byte(`{"data":{"id":"lamp","update_available":true},"status":"ok","transaction":"sumika-ota-1"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if event["action"] != "check" || event["device_name"] != "lamp" || event["status"] != "ok" || event["update_available"] != true {
		t.Errorf("unexpected event: %v", event)
	}
	if _, found := otaTransactions.Load("sumika-ota-1"); found {
		t.Error("transaction should be forgotten once answered")
	}
}

func TestParseOTAResponseErrorUsesTransaction(t *testing.T) {
	otaTransactions.Store("sumika-ota-2", "bedroom")
	event, err := parseOTAResponse(
		"zb2m-sumika/bridge/response/device/ota_update/update",
		[]byte(`{"data":{},"error":"Update of 'bedroom' failed (Timeout)","status":"error","transaction":"sumika-ota-2"}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	if event["action"] != "update" || event["device_name"] != "bedroom" || event["status"] != "error" {
		t.Errorf("unexpected event: %v", event)
	}
	if event["error"] != "Update of 'bedroom' failed (Timeout)" {
		t.Errorf("unexpected error: %v", event["error"])
	}
	if _, present := event["update_available"]; present {
		t.Error("error response should not carry update_available")
	}
}

func TestRequestOTARejectsUnknownAction(t *testing.T) {
	if err := RequestOTA("lamp", "downgrade"); err == nil {
		t.Error("expected an error for an unsupported action")
	}
}
