package data

import "testing"

func TestPersistentExecutionRequiresBothRoles(t *testing.T) {
	for _, e := range []PersistentExecution{{}, {ExecutingOperationID: "op"}, {SourceOperationID: "op"}} {
		if e.Valid() {
			t.Fatal("zero role accepted", e)
		}
	}
	for _, e := range []PersistentExecution{{ExecutingOperationID: "op", SourceOperationID: "op"}, {ExecutingOperationID: "resolver", SourceOperationID: "deploy"}} {
		if !e.Valid() {
			t.Fatal("explicit roles refused", e)
		}
	}
}
