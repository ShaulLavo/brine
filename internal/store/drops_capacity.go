package store

import (
	"context"
	"database/sql"
)

// CheckDropMaterialization rechecks physical floors with all outstanding promises.
// It deliberately overcounts materialized bytes until actual archive disposal.
func (s *Store) CheckDropMaterialization(ctx context.Context, id string, c DropCapacity) error {
	if !c.valid() {
		return ErrInvalid
	}
	_, err := dropWrite(ctx, s, func(tx *sql.Tx) (bool, error) {
		var filesystem string
		var released bool
		if e := tx.QueryRowContext(ctx, "SELECT filesystem,released FROM drop_reservations WHERE upload_id=?", id).Scan(&filesystem, &released); e != nil {
			return false, e
		}
		if filesystem != c.Filesystem || released {
			return false, ErrConflict
		}
		var bytes, inodes int64
		if e := tx.QueryRowContext(ctx, "SELECT COALESCE(sum(COALESCE(m.bytes,r.bytes)),0),COALESCE(sum(COALESCE(m.inodes,r.inodes)),0) FROM drop_reservations r LEFT JOIN drop_materialized_usage m USING(upload_id) WHERE r.filesystem=? AND r.released=0", c.Filesystem).Scan(&bytes, &inodes); e != nil {
			return false, e
		}
		if c.ReserveBytes > c.AvailableBytes || bytes > c.AvailableBytes-c.ReserveBytes || c.ReserveInodes > c.AvailableInodes || inodes > c.AvailableInodes-c.ReserveInodes {
			return false, ErrConflict
		}
		return true, nil
	})
	return err
}

// DropReservedUsage includes archive and expansion promises until verified
// disposal. App admission subtracts these same filesystem-keyed promises.
func (s *Store) DropReservedUsage(ctx context.Context, filesystem string) (uint64, uint64, error) {
	if !digestPattern.MatchString(filesystem) {
		return 0, 0, ErrInvalid
	}
	var bytes, inodes int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(sum(COALESCE(m.bytes,r.bytes)),0),COALESCE(sum(COALESCE(m.inodes,r.inodes)),0) FROM drop_reservations r LEFT JOIN drop_materialized_usage m USING(upload_id) WHERE r.filesystem=? AND r.released=0", filesystem).Scan(&bytes, &inodes)
	if err != nil {
		return 0, 0, err
	}
	if bytes < 0 || inodes < 0 {
		return 0, 0, &IntegrityError{}
	}
	return uint64(bytes), uint64(inodes), nil
}
