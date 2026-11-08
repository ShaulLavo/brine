package sqliteprep

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ShaulLavo/brine/internal/data"
)

func maximumSourceIdentity() SourceIdentity {
	hash := strings.Repeat("f", 64)
	id := strings.Repeat("f", 32)
	l := Location{Device: math.MaxUint64, Inode: math.MaxUint64, MountID: math.MaxUint64, UID: math.MaxUint32, GID: math.MaxUint32, Mode: 0700}
	snapshot := SourceIdentitySnapshot{BootID: "ffffffff-ffff-ffff-ffff-ffffffffffff", CapturedAt: time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC)}
	for i := SourceRoot; i <= SourceJournal; i++ {
		snapshot.Roles[i] = maximumSourceRole(i, l, hash)
	}
	return SourceIdentity{PreparationID: id, OperationID: strings.Repeat("o", 128), App: strings.Repeat("a", 63), DatabaseID: data.DatabaseID(id), IncarnationID: data.AppIncarnationID(id), BindingID: data.ReplicaBindingID(id), EpochID: data.ReplicaEpochID(id), ReleaseID: strings.Repeat("r", 128), ReleaseSHA256: hash, QualificationSHA256: hash, AllocationSHA256: hash, PreparedSHA256: hash, StoppedSHA256: hash, ReceiptSHA256: hash, Snapshot: snapshot}
}

func maximumSourceRole(index SourceRole, l Location, hash string) SourceRoleIdentity {
	l.Inode -= uint64(index)
	key := data.SQLiteFileIdentity{Profile: data.SQLiteFileIdentityXFSLE, FilesystemUUID: strings.Repeat("f", 32), HandleType: 129, HandleHex: fmt.Sprintf("%024x", index+1)}
	r := SourceRoleIdentity{Role: index, Location: l, Key: key}
	if index >= 5 {
		r.Location.Mode = 0600
		r.Member = Member{Presence: Regular, Device: l.Device, Inode: l.Inode, MountID: l.MountID, UID: l.UID, GID: l.GID, Mode: 0600, Links: 1, Size: 1 << 40, MtimeNS: math.MaxInt64, ProofSHA256: hash}
	}
	return r
}

func TestSourceIdentityMaximumCanonicalAndAbsence(t *testing.T) {
	value := maximumSourceIdentity()
	raw, err := value.CanonicalBytes()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("maximum-value eight-role association: %d bytes, cap %d", len(raw), SourceIdentityMaxBytes)
	if len(raw) > SourceIdentityMaxBytes || len(raw) != 5385 {
		t.Fatal("unexpected maximum representation", len(raw))
	}
	decoded, err := DecodeSourceIdentity(raw)
	if err != nil || decoded != value {
		t.Fatal(err)
	}
	value.Snapshot.Roles[SourceWAL] = SourceRoleIdentity{Role: SourceWAL, Member: Member{Presence: Absent}}
	value.Snapshot.Roles[SourceJournal] = SourceRoleIdentity{Role: SourceJournal, Member: Member{Presence: Absent}}
	if _, err = value.CanonicalBytes(); err != nil {
		t.Fatal(err)
	}
}

func TestSourceIdentityStrictCodec(t *testing.T) {
	value := maximumSourceIdentity()
	raw, _ := value.CanonicalBytes()
	for _, bad := range [][]byte{nil, bytes.Repeat([]byte(" "), SourceIdentityMaxBytes+1), append([]byte(" "), raw...), append(raw, byte('\n')), bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":1`), 1), bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":0,"role":0`), 1), bytes.Replace(raw, []byte(`"role":0`), []byte(`"role":0,"extra":true`), 1)} {
		if _, err := DecodeSourceIdentity(bad); err == nil {
			t.Fatal("noncanonical or invalid record admitted")
		}
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	snapshot := object["snapshot"].(map[string]any)
	roles := snapshot["roles"].([]any)
	snapshot["roles"] = append(roles, roles[0])
	bad, _ := json.Marshal(object)
	if _, err := DecodeSourceIdentity(bad); err == nil {
		t.Fatal("extra role admitted")
	}
}

func TestSourceIdentityRoleAndBootControls(t *testing.T) {
	for _, name := range []string{"boot", "key", "role", "absent database", "missing optional", "file mode", "file link", "ancestor ownership", "duplicate inode"} {
		t.Run(name, func(t *testing.T) { testSourceIdentityMutation(t, name) })
	}
}
func testSourceIdentityMutation(t *testing.T, name string) {
	value := maximumSourceIdentity()
	switch name {
	case "boot":
		value.Snapshot.BootID = ""
	case "key":
		value.Snapshot.Roles[SourceDB].Key.HandleHex = ""
	case "role":
		value.Snapshot.Roles[SourceJournal].Role = 8
	case "absent database":
		value.Snapshot.Roles[SourceDB] = SourceRoleIdentity{Role: SourceDB, Member: Member{Presence: Absent}}
	case "missing optional":
		value.Snapshot.Roles[SourceWAL] = SourceRoleIdentity{Role: SourceWAL}
	case "file mode":
		value.Snapshot.Roles[SourceDB].Member.Mode = 0644
	case "file link":
		value.Snapshot.Roles[SourceDB].Member.Links = 2
	case "ancestor ownership":
		value.Snapshot.Roles[SourceApps].Location.UID--
	case "duplicate inode":
		value.Snapshot.Roles[SourceApps].Location.Inode = value.Snapshot.Roles[SourceRoot].Location.Inode
	}
	if value.Validate() == nil {
		t.Fatal("invalid identity admitted", name)
	}
}
