package buildimage

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"github.com/ShaulLavo/brine/internal/result"
)

const maxCacheRecordBytes = 16 * 1024

type cacheKey struct {
	Target     string `json:"target"`
	App        string `json:"app"`
	CommitSHA  string `json:"commit_sha"`
	Platform   string `json:"platform"`
	Repository string `json:"repository"`
	Context    string `json:"context"`
	Dockerfile string `json:"dockerfile"`
}

func (k cacheKey) hash() (string, error) {
	raw, err := json.Marshal(k)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Record stores a pushed image digest for one (target, app, commit, platform, build inputs) tuple.
type Record struct {
	Target     string    `json:"target"`
	App        string    `json:"app"`
	CommitSHA  string    `json:"commit_sha"`
	Platform   string    `json:"platform"`
	Repository string    `json:"repository"`
	Context    string    `json:"context"`
	Dockerfile string    `json:"dockerfile"`
	Digest     string    `json:"digest"`
	Image      string    `json:"image"`
	CreatedAt  time.Time `json:"created_at"`
}

func (r Record) matches(k cacheKey) bool {
	if r.Target != k.Target || r.App != k.App || r.CommitSHA != k.CommitSHA || r.Platform != k.Platform {
		return false
	}
	if r.Repository != k.Repository || r.Context != k.Context || r.Dockerfile != k.Dockerfile {
		return false
	}
	return digestPattern.MatchString(r.Digest) && r.Image == k.Repository+"@"+r.Digest
}

func loadRecord(cacheDir, keyHash string, key cacheKey) (Record, bool, error) {
	info, err := os.Lstat(cacheDir)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return Record{}, false, result.New(result.InvalidUsage, errors.New("build cache directory must be a private 0700 directory"))
	}
	root, err := os.OpenRoot(cacheDir)
	if err != nil {
		return Record{}, false, err
	}
	defer func() { _ = root.Close() }()
	name := keyHash + ".json"
	file, err := root.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	defer func() { _ = file.Close() }()
	entry, err := root.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		return Record{}, false, result.New(result.InvalidUsage, errors.New("build cache entry must be a regular file"))
	}
	finfo, err := file.Stat()
	if err != nil || !finfo.Mode().IsRegular() || finfo.Mode().Perm() != 0600 || finfo.Size() > maxCacheRecordBytes {
		return Record{}, false, result.New(result.InvalidUsage, errors.New("build cache entry has invalid permissions or size"))
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxCacheRecordBytes+1))
	if err != nil || len(raw) > maxCacheRecordBytes {
		return Record{}, false, result.New(result.InvalidUsage, errors.New("build cache entry unreadable or too large"))
	}
	var record Record
	if err := json.Unmarshal(raw, &record); err != nil || !record.matches(key) {
		return Record{}, false, result.New(result.InvalidUsage, errors.New("build cache entry is corrupt or mismatched"))
	}
	return record, true, nil
}

func saveRecord(cacheDir, keyHash string, record Record) error {
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(cacheDir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		return result.New(result.InvalidUsage, errors.New("build cache directory must be a private 0700 directory"))
	}
	root, err := os.OpenRoot(cacheDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmpName, err := randomTempName(keyHash)
	if err != nil {
		return err
	}
	file, err := root.OpenFile(tmpName, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(raw)
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	if err := root.Rename(tmpName, keyHash+".json"); err != nil {
		_ = root.Remove(tmpName)
		return err
	}
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func randomTempName(prefix string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + ".tmp." + hex.EncodeToString(b[:]), nil
}
