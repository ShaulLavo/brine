package host

import (
	"errors"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
)

var errSQLiteStagingLimit = errors.New("staging_limit_unavailable")

type sqliteChangeLimits = sqliteswap.ResourceLimits

func sqliteChangeBudget(l sqliteChangeLimits) (sqliteswap.ResourceBudget, error) {
	return sqliteswap.NewResourceBudget(l)
}
func sqliteChangeWritableBytes(l sqliteChangeLimits) int64 {
	return min(l.CandidateBytes, l.JournalBytes, l.PrivateSHMBytes)
}
func sqliteChangeValidateLimits(l sqliteChangeLimits) error {
	if _, err := sqliteChangeBudget(l); err != nil {
		return errSQLiteStagingLimit
	}
	if l.CandidateBytes < 4096 || l.JournalBytes < 4096 || l.PrivateSHMBytes < 32768 || l.MemoryBytes < 128<<20 || l.MemoryBytes > 16<<30 {
		return errSQLiteStagingLimit
	}
	return nil
}
func sqliteChangeBudgetSHA(l sqliteChangeLimits) string {
	b, err := sqliteChangeBudget(l)
	if err != nil {
		return ""
	}
	sha, _ := b.SHA256()
	return sha
}
