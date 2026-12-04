package ops

import (
	"encoding/json"
	"testing"
)

func TestRecoveryBlockerEventSchema(t *testing.T) {
	deploy := Operation{Kind: Deploy, ID: "op1", App: "web"}
	cases := []struct {
		name    string
		op      Operation
		payload string
		valid   bool
	}{
		{"foreign app", deploy, `{"operation_id":"op2","app":"maple"}`, true},
		{"host-wide", deploy, `{"operation_id":"op2","app":""}`, true},
		{"resolve run", Operation{Kind: Resolve, ID: "op1", App: "web"}, `{"operation_id":"op2","app":"maple"}`, true},
		{"own app", deploy, `{"operation_id":"op2","app":"web"}`, false},
		{"itself", deploy, `{"operation_id":"op1","app":"maple"}`, false},
		{"invalid app", deploy, `{"operation_id":"op2","app":"Maple"}`, false},
		{"invalid id", deploy, `{"operation_id":"op:2","app":"maple"}`, false},
		{"missing app", deploy, `{"operation_id":"op2"}`, false},
		{"extra field", deploy, `{"operation_id":"op2","app":"maple","state":"failed"}`, false},
		{"task run", Operation{Kind: RestoreTest, ID: "op1", App: "web"}, `{"operation_id":"op2","app":"maple"}`, false},
		{"secret run", Operation{Kind: SecretSet, ID: "op1", App: "web"}, `{"operation_id":"op2","app":"maple"}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOperationEvent(tc.op, Event{Kind: "recovery_blocker", Payload: json.RawMessage(tc.payload)})
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v error=%v", tc.valid, err)
			}
		})
	}
	failure, _ := json.Marshal(FailurePayload{Code: "host_recovery_pending"})
	if err := ValidateEvent(Event{Kind: "failure", Payload: failure}); err != nil {
		t.Fatal(err)
	}
}
