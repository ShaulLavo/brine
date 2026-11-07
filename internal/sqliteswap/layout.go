package sqliteswap

import "github.com/ShaulLavo/brine/internal/sqliteprep"

type LayoutState string

const (
	OriginalLive      LayoutState = "original_live"
	OriginalPreserved LayoutState = "original_preserved"
	TargetLive        LayoutState = "target_live"
	Conflict          LayoutState = "conflict"
)

// Layout separates late staged evidence from the immutable claim. A candidate
// does not exist at claim time. Its seal must be joined to the staged proof.
type Layout struct {
	Source          BundleSeal
	Candidate       *CandidateSeal
	LiveParent      sqliteprep.Location
	StagedParent    sqliteprep.Location
	PreservedParent sqliteprep.Location
}

func (l Layout) Validate() error {
	if l.Source.Validate() != nil {
		return ErrRecord
	}
	parents := [...]sqliteprep.Location{l.LiveParent, l.StagedParent, l.PreservedParent}
	for n, parent := range parents {
		if !safeParent(parent, l.Source.Directory) || aliasesParent(parent, parents[:n]) {
			return ErrRecord
		}
	}
	if l.Candidate == nil {
		return nil
	}
	c := *l.Candidate
	if c.Validate() != nil || c.Directory.Device != l.Source.Directory.Device || c.Directory.MountID != l.Source.Directory.MountID || c.Directory.UID != l.Source.Directory.UID || c.Directory.GID != l.Source.Directory.GID || c.Directory.Inode == l.Source.Directory.Inode || aliasesParent(c.Directory, parents[:]) || duplicateInode(c.DB.Inode, []MemberSeal{l.Source.DB, l.Source.WAL, l.Source.SHM, l.Source.Journal, l.Source.Metadata}) {
		return ErrRecord
	}
	return nil
}

func safeParent(parent, source sqliteprep.Location) bool {
	return parent.Validate() == nil && parent.Device == source.Device && parent.MountID == source.MountID && parent.UID == source.UID && parent.GID == source.GID && parent.Inode != source.Inode
}

func aliasesParent(location sqliteprep.Location, parents []sqliteprep.Location) bool {
	for _, parent := range parents {
		if location.Device == parent.Device && location.Inode == parent.Inode {
			return true
		}
	}
	return false
}

// LocationObservation is unknown at its zero value, never absent. Constructors consume
// host observations only. They establish no pinned-handle or durability proof.
type LocationObservation struct {
	kind      string
	parent    sqliteprep.Location
	bundle    BundleSeal
	candidate CandidateSeal
}

func ObserveAbsent(parent sqliteprep.Location) LocationObservation {
	return LocationObservation{kind: "absent", parent: parent}
}
func ObserveBundle(parent sqliteprep.Location, bundle BundleSeal) LocationObservation {
	return LocationObservation{kind: "bundle", parent: parent, bundle: bundle}
}
func ObserveCandidate(parent sqliteprep.Location, candidate CandidateSeal) LocationObservation {
	return LocationObservation{kind: "candidate", parent: parent, candidate: candidate}
}
func (o LocationObservation) absent(parent sqliteprep.Location) bool {
	return o.kind == "absent" && o.parent == parent
}
func (o LocationObservation) original(parent sqliteprep.Location, source BundleSeal) bool {
	return o.kind == "bundle" && o.parent == parent && o.bundle == source
}
func (o LocationObservation) target(parent sqliteprep.Location, candidate *CandidateSeal) bool {
	return candidate != nil && o.kind == "candidate" && o.parent == parent && o.candidate == *candidate
}

type LayoutObservation struct {
	Live      LocationObservation
	Staged    LocationObservation
	Preserved LocationObservation
}

func Classify(l Layout, o LayoutObservation) LayoutState {
	if l.Validate() != nil {
		return Conflict
	}
	staged := o.Staged.target(l.StagedParent, l.Candidate)
	stageAbsent := o.Staged.absent(l.StagedParent)
	if o.Live.original(l.LiveParent, l.Source) && (staged || stageAbsent) && o.Preserved.absent(l.PreservedParent) {
		return OriginalLive
	}
	if o.Live.absent(l.LiveParent) && staged && o.Preserved.original(l.PreservedParent, l.Source) {
		return OriginalPreserved
	}
	if o.Live.target(l.LiveParent, l.Candidate) && stageAbsent && o.Preserved.original(l.PreservedParent, l.Source) {
		return TargetLive
	}
	return Conflict
}
