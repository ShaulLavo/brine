package data

// PersistentExecution identifies the caller and its founding deploy. It is
// comparison input, not permission to probe, allocate or restart anything.
type PersistentExecution struct {
	ExecutingOperationID string
	SourceOperationID    string
}

func (e PersistentExecution) Valid() bool {
	return e.ExecutingOperationID != "" && len(e.ExecutingOperationID) <= 256 && e.SourceOperationID != "" && len(e.SourceOperationID) <= 256
}
