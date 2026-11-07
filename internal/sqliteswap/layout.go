package sqliteswap

import (
	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
)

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
	OperationID     string
	DatabaseID      data.DatabaseID
	Source          BundleSeal
	Candidate       *CandidateSeal
	LiveParent      Parent
	StagedParent    Parent
	PreservedParent Parent
}

func (l Layout) Validate() error {
	if l.Source.Validate() != nil || !operationID.MatchString(l.OperationID) || !data.ValidID(string(l.DatabaseID)) {
		return ErrRecord
	}
	parents := [...]Parent{l.LiveParent, l.StagedParent, l.PreservedParent}
	branches := [...]ParentBranch{"", StagingBranch, PreservingBranch}
	for n, parent := range parents {
		if !parent.validate(l, branches[n]) || parent.aliases(parents[:n]) {
			return ErrRecord
		}
	}
	if l.Candidate == nil {
		return nil
	}
	c := *l.Candidate
	if c.Validate() != nil || c.Directory.Device != l.Source.Directory.Device || c.Directory.MountID != l.Source.Directory.MountID || c.Directory.UID != l.Source.Directory.UID || c.Directory.GID != l.Source.Directory.GID || c.Directory.Inode == l.Source.Directory.Inode || aliasesParent(c.Directory, []sqliteprep.Location{l.LiveParent.anchor(), l.StagedParent.anchor(), l.PreservedParent.anchor()}) || duplicateInode(c.DB.Inode, []MemberSeal{l.Source.DB, l.Source.WAL, l.Source.SHM, l.Source.Journal, l.Source.Metadata}) {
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
	parent    Parent
	bundle    BundleSeal
	candidate CandidateSeal
}

func ObserveAbsent(parent Parent) LocationObservation {
	return LocationObservation{kind: "absent", parent: parent}
}
func ObserveBundle(parent Parent, bundle BundleSeal) LocationObservation {
	return LocationObservation{kind: "bundle", parent: parent, bundle: bundle}
}
func ObserveCandidate(parent Parent, candidate CandidateSeal) LocationObservation {
	return LocationObservation{kind: "candidate", parent: parent, candidate: candidate}
}
func (o LocationObservation) absent(parent Parent) bool {
	return o.kind == "absent" && o.parent.same(parent)
}
func (o LocationObservation) original(parent Parent, source BundleSeal) bool {
	return parent.Absence == nil && o.kind == "bundle" && o.parent.same(parent) && o.bundle == source
}
func (o LocationObservation) target(parent Parent, candidate *CandidateSeal) bool {
	return parent.Absence == nil && candidate != nil && o.kind == "candidate" && o.parent.same(parent) && o.candidate == *candidate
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

func (o LocationObservation) IsCandidate(parent Parent, candidate CandidateSeal) bool {
	return o.target(parent, &candidate)
}

// OriginalLiveWithoutStaging checks only the untouched live and preserved
// locations. It does not classify construction, cleanup or unknown staging.
func OriginalLiveWithoutStaging(l Layout, o LayoutObservation) bool {
	return l.Validate() == nil && o.Live.original(l.LiveParent, l.Source) && o.Preserved.absent(l.PreservedParent)
}
func (o LocationObservation) Snapshot() LocationObservation {
	if o.parent.Absence != nil {
		absence := *o.parent.Absence
		o.parent.Absence = &absence
	}
	return o
}
