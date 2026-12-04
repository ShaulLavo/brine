package ops

import "testing"

func TestWorkerStartFailureRequiresAFixedStage(t *testing.T) {
	cases := []struct {
		payload string
		valid   bool
	}{
		{`{"code":"worker_start_failed","stage":"control_store"}`, true},
		{`{"code":"worker_start_failed","stage":"runner_storage"}`, true},
		{`{"code":"worker_start_failed","stage":"policy"}`, true},
		{`{"code":"worker_start_failed","stage":"runtime"}`, true},
		{`{"code":"lock_unavailable"}`, true},
		{`{"code":"worker_start_failed"}`, false},
		{`{"code":"worker_start_failed","stage":"database is locked"}`, false},
		{`{"code":"lock_unavailable","stage":"policy"}`, false},
		{`{"code":"lock_unavailable","stage":""}`, false},
		{`{"code":"worker_start_failed","stage":""}`, false},
		{`{"code":"worker_start_failed","stage":"policy","detail":"x"}`, false},
		{`{"code":"worker_start_failed","stage":7}`, false},
	}
	for _, tc := range cases {
		err := ValidateEvent(Event{Kind: "failure", Payload: []byte(tc.payload)})
		if (err == nil) != tc.valid {
			t.Errorf("%s: valid=%v, error %v", tc.payload, tc.valid, err)
		}
	}
}
