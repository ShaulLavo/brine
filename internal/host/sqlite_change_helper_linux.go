//go:build linux

package host

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unsafe"

	"github.com/ShaulLavo/brine/internal/data"
	"github.com/ShaulLavo/brine/internal/sqliteprep"
	"github.com/ShaulLavo/brine/internal/sqliteswap"
	"golang.org/x/sys/unix"
	"modernc.org/sqlite"
)

// The helper requires Landlock TSYNC. Thread-local confinement would let Go's
// connection opener or a later goroutine bypass the output inode allowlist.
func sqliteChangeSandbox(l sqliteChangeLimits, outputs ...int) error {
	abi, _, probeErr := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, 0, 0, unix.LANDLOCK_CREATE_RULESET_VERSION)
	if probeErr != 0 || abi < 8 {
		return errSQLiteStagingLimit
	}
	rights := uint64(unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE | unix.LANDLOCK_ACCESS_FS_REMOVE_DIR | unix.LANDLOCK_ACCESS_FS_REMOVE_FILE | unix.LANDLOCK_ACCESS_FS_MAKE_CHAR | unix.LANDLOCK_ACCESS_FS_MAKE_DIR | unix.LANDLOCK_ACCESS_FS_MAKE_REG | unix.LANDLOCK_ACCESS_FS_MAKE_SOCK | unix.LANDLOCK_ACCESS_FS_MAKE_FIFO | unix.LANDLOCK_ACCESS_FS_MAKE_BLOCK | unix.LANDLOCK_ACCESS_FS_MAKE_SYM | unix.LANDLOCK_ACCESS_FS_REFER | unix.LANDLOCK_ACCESS_FS_EXECUTE)
	attr := unix.LandlockRulesetAttr{Access_fs: rights, Access_net: unix.LANDLOCK_ACCESS_NET_BIND_TCP | unix.LANDLOCK_ACCESS_NET_CONNECT_TCP}
	fd, _, errno := unix.Syscall(unix.SYS_LANDLOCK_CREATE_RULESET, uintptr(unsafe.Pointer(&attr)), 16, 0) //nolint:gosec // Fixed Linux Landlock UAPI struct, kept alive for this syscall.
	if errno != 0 {
		return errSQLiteStagingLimit
	}
	defer func() { _ = unix.Close(int(fd)) }() //nolint:gosec // A successful syscall returns a descriptor.
	for _, output := range outputs {
		rule := unix.LandlockPathBeneathAttr{Allowed_access: unix.LANDLOCK_ACCESS_FS_WRITE_FILE | unix.LANDLOCK_ACCESS_FS_TRUNCATE, Parent_fd: int32(output)} //nolint:gosec // Fixed inherited descriptors.
		_, _, errno = unix.Syscall6(unix.SYS_LANDLOCK_ADD_RULE, fd, unix.LANDLOCK_RULE_PATH_BENEATH, uintptr(unsafe.Pointer(&rule)), 0, 0, 0)                 //nolint:gosec // Fixed Landlock path rule with an admitted inherited descriptor.
		if errno != 0 {
			return errSQLiteStagingLimit
		}
	}
	if unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return errSQLiteStagingLimit
	}
	_, _, errno = unix.Syscall(unix.SYS_LANDLOCK_RESTRICT_SELF, fd, unix.LANDLOCK_RESTRICT_SELF_TSYNC, 0)
	if errno != 0 {
		return errSQLiteStagingLimit
	}
	if err := sqliteChangeMemoryLimit(l.MemoryBytes); err != nil {
		return err
	}
	return sqliteChangeFileLimit(sqliteChangeWritableBytes(l))
}

func sqliteChangeMemoryLimit(maximum uint64) error {
	raw, err := os.ReadFile("/proc/self/statm")
	fields := strings.Fields(string(raw))
	if err != nil || len(fields) != 7 {
		return errSQLiteStagingLimit
	}
	pages, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil || pages > maximum/uint64(os.Getpagesize()) { //nolint:gosec // Kernel page size is positive.
		return errSQLiteStagingLimit
	} //nolint:gosec // Page size is positive.
	var old unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_AS, &old) != nil || old.Max < maximum {
		return errSQLiteStagingLimit
	}
	return unix.Setrlimit(unix.RLIMIT_AS, &unix.Rlimit{Cur: maximum, Max: maximum})
}
func sqliteChangeFileLimit(maximum int64) error {
	if maximum < 4096 {
		return errSQLiteStagingLimit
	}
	n := uint64(maximum) //nolint:gosec // Positive validated limit.
	return unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: n, Max: n})
}

func sqliteChangeHelperFiles(in sqliteChangeHelperInput) ([]*os.File, error) {
	if sqliteChangeValidateLimits(in.Limits) != nil || in.Filename == "" || strings.ContainsAny(in.Filename, "/\x00") || len(in.Invariants) > 64 {
		return nil, errSQLiteStagingLimit
	}
	files := []*os.File{os.NewFile(3, "source"), os.NewFile(4, "candidate-directory"), os.NewFile(5, "candidate"), os.NewFile(6, "journal"), os.NewFile(7, "private-shm")}
	for _, file := range files[:2] {
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY {
			return files, errSQLiteStagingLimit
		}
	}
	source, err := sqliteSwapLocation(files[0])
	target, targetErr := sqliteSwapLocation(files[1])
	if err != nil || targetErr != nil || source.Device != target.Device || source.MountID != target.MountID || source.Inode == target.Inode || int64(source.UID) != int64(os.Geteuid()) || target.UID != source.UID {
		return files, errSQLiteStagingLimit
	} //nolint:gosec // Nonnegative runner UID.
	shm := os.NewFile(7, "private-shm")
	flags, flagErr := unix.FcntlInt(shm.Fd(), unix.F_GETFL, 0)
	member, stat, statErr := sqliteSwapMember(files[0], in.Filename+"-shm")
	if flagErr != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || statErr != nil || member.Size != 0 || member.Mode != 0600 || member.Links != 1 || !sameInode(shm, stat) {
		return files, errSQLiteStagingLimit
	}
	if err = sqliteChangeInputSupport(files[0], in.Filename); err != nil {
		return files, err
	}
	if err = sqliteChangeValidateInputFiles(files[0], in, source); err != nil {
		return files, err
	}
	names, err := sqliteSwapNames(files[1], 2)
	if err != nil || len(names) != 2 || names[0] != in.Filename || names[1] != in.Filename+"-journal" {
		return files, errSQLiteStagingLimit
	}
	for i, file := range files[2:4] {
		name := in.Filename
		if i == 1 {
			name += "-journal"
		}
		m, stat, err := sqliteSwapMember(files[1], name)
		flags, flagErr := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		if err != nil || flagErr != nil || flags&unix.O_ACCMODE != unix.O_RDONLY || !sameInode(file, stat) || m.Size != 0 || stat.Mnt_id != target.MountID || m.Mode != 0600 || m.Links != 1 || m.UID != source.UID || m.Device != source.Device {
			return files, errSQLiteStagingLimit
		}
	}
	return files, nil
}

func runSQLiteChangeHelper(ctx context.Context, in sqliteChangeHelperInput) (data.SQLiteSchemaObservation, error) {
	files, err := sqliteChangeHelperFiles(in)
	defer func() {
		for _, file := range files {
			_ = file.Close()
		}
	}()
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	if err = sqliteChangeCloseUnexpectedFDs(); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	runtime.GOMAXPROCS(1)
	if err = sqliteChangeSandbox(in.Limits, 5, 6, 7); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}

	return sqliteChangeMigrate(ctx, in)
}

func sqliteChangeURI(path, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", mode)
	if mode == "rw" {
		q.Set("_txlock", "immediate")
	}
	for _, p := range []string{"foreign_keys(ON)", "temp_store(MEMORY)", "mmap_size(0)", "busy_timeout(0)"} {
		q.Add("_pragma", p)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func sqliteChangeMigrate(ctx context.Context, in sqliteChangeHelperInput) (data.SQLiteSchemaObservation, error) {
	db, err := sql.Open("sqlite", sqliteChangeURI("/proc/self/fd/4/"+in.Filename, "rw"))
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if err = sqliteChangePragmas(ctx, db, in.Limits); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	if err = sqliteChangeCopyPages(ctx, db, in.Filename); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = data.ApplyAdditiveMigration(ctx, tx, in.Migration); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	if err = tx.Commit(); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	if _, err = db.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	if err = db.Close(); err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	verified, verifyErr := sqliteChangeVerify(ctx, in)
	if verifyErr != nil {
		return verified, verifyErr
	}
	return verified, nil
}

func sqliteChangePragmas(ctx context.Context, db *sql.DB, l sqliteChangeLimits) error {
	var pageSize, pages int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&pageSize); err != nil || pageSize < 512 {
		return errSQLiteStagingLimit
	}
	// Both page backup and DDL use the conservative min(C,J) file ceiling.
	// max_page_count is additional protection, not the backup write limit.
	queries := []string{"PRAGMA journal_mode=PERSIST", "PRAGMA synchronous=FULL", fmt.Sprintf("PRAGMA hard_heap_limit=%d", l.MemoryBytes/4), fmt.Sprintf("PRAGMA max_page_count=%d", sqliteChangeWritableBytes(l)/pageSize)}
	for _, query := range queries {
		if _, err := db.ExecContext(ctx, query); err != nil {
			return err
		}
	}
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&pages); err != nil || pages > sqliteChangeWritableBytes(l)/pageSize {
		return errSQLiteStagingLimit
	}
	return nil
}

func sqliteChangeVerify(ctx context.Context, in sqliteChangeHelperInput) (data.SQLiteSchemaObservation, error) {
	db, err := sql.Open("sqlite", sqliteChangeURI("/proc/self/fd/4/"+in.Filename, "ro"))
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return data.SQLiteSchemaObservation{}, err
	}
	defer func() { _ = tx.Rollback() }()
	observed := data.ObserveSQLiteSchemaTransaction(ctx, tx, in.Migration.Database, []data.SQLiteSchemaDefinition{in.Migration.Destination})
	if observed.State != data.VerifiedSchema {
		return observed, errSQLiteSwap
	}
	if err = sqliteChangeForeignKeys(ctx, tx); err != nil {
		return observed, err
	}
	for _, check := range in.Invariants {
		if err = sqliteChangeInvariant(ctx, tx, check, in.Migration.Database); err != nil {
			return observed, err
		}
	}
	if err = tx.Commit(); err != nil {
		return observed, err
	}
	return observed, db.Close()
}

func sqliteChangeInvariant(ctx context.Context, tx *sql.Tx, c data.RestoreInvariant, database data.DatabaseName) error {
	if c.Validate() != nil || c.Database != database {
		return errSQLiteSwap
	}
	table := `"` + c.Table + `"`
	column := `"` + c.Column + `"`
	query := "SELECT count(*) FROM " + table
	wanted := int64(0)
	switch c.Kind {
	case "row_count":
		wanted = c.Count
	case "non_null":
		query += " WHERE " + column + " IS NULL"
	case "integer_range":
		query += " WHERE typeof(" + column + ") != 'integer' OR " + column + " < " + strconv.FormatInt(c.Minimum, 10) + " OR " + column + " > " + strconv.FormatInt(c.Maximum, 10)
	default:
		return errSQLiteSwap
	}
	var actual int64
	if err := tx.QueryRowContext(ctx, query).Scan(&actual); err != nil || actual != wanted {
		return errSQLiteSwap
	}
	return nil
}

type sqliteChangePageRestorer interface {
	NewRestore(string) (*sqlite.Backup, error)
}

func sqliteChangeCopyPages(ctx context.Context, db *sql.DB, filename string) (resultErr error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, conn.Close()) }()
	return conn.Raw(func(driver any) error {
		restorer, ok := driver.(sqliteChangePageRestorer)
		if !ok {
			return errSQLiteStagingLimit
		}
		backup, err := restorer.NewRestore(sqliteChangeURI("/proc/self/fd/3/"+filename, "ro"))
		if err != nil {
			return err
		}
		stepErr := sqliteChangeStepPages(ctx, backup)
		return errors.Join(stepErr, backup.Finish())
	})
}
func sqliteChangeStepPages(ctx context.Context, backup *sqlite.Backup) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		more, err := backup.Step(32)
		if err != nil || !more {
			return err
		}
	}
}

func sqliteChangeCloseUnexpectedFDs() error {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return errSQLiteStagingLimit
	}
	for _, entry := range entries {
		fd, parseErr := strconv.Atoi(entry.Name())
		if parseErr != nil || fd <= 7 {
			continue
		}
		target, linkErr := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if errors.Is(linkErr, os.ErrNotExist) {
			continue
		}
		if linkErr != nil {
			return errSQLiteStagingLimit
		}
		if target == "anon_inode:[eventpoll]" || target == "anon_inode:[eventfd]" {
			continue
		}
		if err = unix.Close(fd); err != nil {
			return errSQLiteStagingLimit
		}
	}
	return nil
}

func sqliteChangeForeignKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() {
		return errSQLiteSwap
	}
	return rows.Err()
}

func sqliteChangeValidateInputFiles(dir *os.File, in sqliteChangeHelperInput, l sqliteprep.Location) error {
	total := int64(0)
	for _, suffix := range sqliteSourceSuffixes {
		member, stat, err := sqliteSwapMember(dir, in.Filename+suffix)
		if err != nil {
			return err
		}
		if member.Kind == sqliteswap.Absent && suffix != "" {
			continue
		}
		if member.Kind != sqliteswap.Regular || member.Mode != 0600 || member.Links != 1 || member.Device != l.Device || stat.Mnt_id != l.MountID || member.UID != l.UID || member.GID != l.GID || member.Size > in.Limits.SourceBytes-total {
			return errSQLiteStagingLimit
		}
		total += member.Size
	}
	return nil
}

// The two-output adapter cannot normalize a WAL-format destination without
// additional bounded WAL/SHM outputs. Refuse before even initializing output.
func sqliteChangeInputSupport(dir *os.File, filename string) error {
	fd, err := unix.Openat(int(dir.Fd()), filename, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return errSQLiteStagingLimit
	}
	file := os.NewFile(uintptr(fd), filename)
	var header [20]byte
	_, readErr := file.ReadAt(header[:], 0)
	closeErr := file.Close()
	if readErr != nil || closeErr != nil || header[18] != 1 || header[19] != 1 {
		return errSQLiteStagingLimit
	}
	return nil
}
