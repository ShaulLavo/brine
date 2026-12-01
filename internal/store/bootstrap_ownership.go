package store

type BootstrapFile struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type BootstrapProof struct {
	Generation uint64           `json:"generation"`
	Revision   uint64           `json:"revision"`
	Files      [3]BootstrapFile `json:"files"`
	Partial    bool             `json:"partial,omitempty"`
}
