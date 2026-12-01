package data

type ArchiveBinding struct {
	BindingID    ReplicaBindingID `json:"binding_id"`
	DatabaseID   DatabaseID       `json:"database_id"`
	Destination  Destination      `json:"destination"`
	EpochID      ReplicaEpochID   `json:"epoch_id"`
	RemotePrefix string           `json:"remote_prefix"`
}
