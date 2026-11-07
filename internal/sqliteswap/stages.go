// Package sqliteswap describes SQLite staged replacement. Its values identify
// evidence for protected store joins and never grant permission to mutate data.
package sqliteswap

type Purpose string

const (
	MigrateSchema Purpose = "migrate_schema"
	LiveRestore   Purpose = "live_restore"
)

type Stage string

const (
	Claimed        Stage = "claimed"
	StageIntent    Stage = "stage_intent"
	Staged         Stage = "staged"
	PreserveIntent Stage = "preserve_intent"
	Preserved      Stage = "preserved"
	PromoteIntent  Stage = "promote_intent"
	Promoted       Stage = "promoted"
	UnitsIntent    Stage = "units_intent"
	UnitsInstalled Stage = "units_installed"
	Completed      Stage = "completed"
	AbandonIntent  Stage = "abandon_intent"
	RevertIntent   Stage = "revert_intent"
	Reverted       Stage = "reverted"
	Abandoned      Stage = "abandoned"
)

type edge struct{ from, to Stage }

var edges = map[edge]bool{
	{Claimed, StageIntent}: true, {StageIntent, Staged}: true,
	{Staged, PreserveIntent}: true, {PreserveIntent, Preserved}: true,
	{Preserved, PromoteIntent}: true, {PromoteIntent, Promoted}: true,
	{Promoted, UnitsIntent}: true, {UnitsIntent, UnitsInstalled}: true,
	{UnitsInstalled, Completed}: true,
	{Claimed, AbandonIntent}:    true, {StageIntent, AbandonIntent}: true,
	{Staged, AbandonIntent}: true, {PreserveIntent, AbandonIntent}: true,
	{Preserved, AbandonIntent}: true, {PromoteIntent, AbandonIntent}: true,
	{AbandonIntent, RevertIntent}: true, {RevertIntent, Reverted}: true,
	{Reverted, Abandoned}: true, {AbandonIntent, Abandoned}: true,
}

// Next checks structural ordering only. RecordAbandon additionally requires
// layout evidence because a pending promote may already have moved the target.
func Next(p Purpose, from, to Stage) bool {
	return validPurpose(p) && edges[edge{from, to}]
}

func validPurpose(p Purpose) bool { return p == MigrateSchema || p == LiveRestore }

func pending(s Stage) bool {
	return s == StageIntent || s == PreserveIntent || s == PromoteIntent || s == UnitsIntent || s == AbandonIntent || s == RevertIntent
}

func terminal(s Stage) bool { return s == Completed || s == Abandoned }

// CanAbandon is intentionally independent of remote credentials and policy.
func CanAbandon(p Purpose, from Stage, layout LayoutState) bool {
	if !Next(p, from, AbandonIntent) {
		return false
	}
	switch from {
	case Claimed, StageIntent, Staged:
		return layout == OriginalLive
	case PreserveIntent:
		return layout == OriginalLive || layout == OriginalPreserved
	case Preserved, PromoteIntent:
		return layout == OriginalPreserved
	default:
		return false
	}
}
