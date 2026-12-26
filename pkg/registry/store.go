package registry

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/google/uuid"
)

// defaultRegistryPath returns the default path for the fault registry file.
// It resolves to $HOME/.entropy/registry.json, or falls back to
// ./.entropy/registry.json if the home directory is not available.
func defaultRegistryPath() string {
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".entropy", "registry.json")
	}
	return filepath.Join(".entropy", "registry.json")
}

// registryFile is the on-disk serialization format.
type registryFile struct {
	Version int            `json:"version"`
	Records []*FaultRecord `json:"records"`
}

const registryVersion = 1

// Open loads (or creates) a FaultRegistry at the given path.
// If path is empty, the default path ($HOME/.entropy/registry.json) is used.
// If the file does not exist yet, an empty registry is returned.
func Open(path string) (*FaultRegistry, error) {
	if path == "" {
		path = defaultRegistryPath()
	}

	// Ensure the parent directory exists
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("registry: cannot create directory for registry file: %w", err)
	}

	r := &FaultRegistry{
		path:    path,
		records: make(map[string]*FaultRecord),
	}

	unlock, err := r.lockFile()
	if err != nil {
		return nil, err
	}
	defer unlock()

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		// First run — start with an empty registry
		return r, nil
	}
	if err != nil {
		return nil, fmt.Errorf("registry: failed to read registry file at %s: %w", path, err)
	}

	var f registryFile
	if err := json.Unmarshal(data, &f); err != nil {
		// Corrupted file — log and start fresh to avoid blocking the engine.
		// The corrupted file is renamed for forensic inspection.
		corruptPath := path + ".corrupt"
		_ = os.Rename(path, corruptPath)
		fmt.Fprintf(os.Stderr, "[registry] WARNING: corrupt registry file, starting fresh. Original saved to %s\n", corruptPath)
		return r, nil
	}

	for _, rec := range f.Records {
		r.records[rec.ID] = rec
	}

	return r, nil
}

// Write adds or updates a FaultRecord in the registry and persists the change atomically.
// If record.ID is empty, a new UUID is generated and assigned.
// Returns the final record ID.
func (r *FaultRegistry) Write(record FaultRecord) (string, error) {
	if record.ID == "" {
		record.ID = uuid.NewString()
	}
	if record.InjectedAt.IsZero() {
		record.InjectedAt = time.Now().UTC()
	}

	if record.OwnerPID == 0 {
		record.OwnerPID = os.Getpid()
	}

	err := r.update(func(records map[string]*FaultRecord) error {
		records[record.ID] = &record
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("registry: failed to persist after Write: %w", err)
	}

	return record.ID, nil
}

// MarkReverted marks a fault record as successfully reverted and persists the change.
// It is idempotent: calling it on an already-reverted record is a no-op.
func (r *FaultRegistry) MarkReverted(id string) error {
	r.mu.RLock()
	_, known := r.records[id]
	r.mu.RUnlock()

	return r.update(func(records map[string]*FaultRecord) error {
		rec, ok := records[id]
		if !ok {
			if known {
				// Another process already reverted and collected it.
				return nil
			}
			return fmt.Errorf("registry: record %q not found", id)
		}
		if !rec.Reverted {
			now := time.Now().UTC()
			rec.Reverted = true
			rec.RevertedAt = &now
		}
		return nil
	})
}

// ListActive returns all FaultRecords that have not yet been reverted.
// The returned slice is a deep copy; mutations do not affect the registry state.
func (r *FaultRegistry) ListActive() []FaultRecord {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var active []FaultRecord
	for _, rec := range r.records {
		if !rec.Reverted {
			cp := *rec
			active = append(active, cp)
		}
	}
	return active
}

// ListAll returns every FaultRecord, including already-reverted ones.
// Intended for the `entropy registry list` CLI command.
func (r *FaultRegistry) ListAll() []FaultRecord {
	r.mu.RLock()
	defer r.mu.RUnlock()

	all := make([]FaultRecord, 0, len(r.records))
	for _, rec := range r.records {
		all = append(all, *rec)
	}
	return all
}

// GarbageCollect removes all records that have been reverted, freeing disk space.
// Returns the number of records removed.
func (r *FaultRegistry) GarbageCollect() (int, error) {
	r.mu.RLock()
	pending := false
	for _, rec := range r.records {
		pending = pending || rec.Reverted
	}
	r.mu.RUnlock()
	if !pending {
		return 0, nil
	}

	removed := 0
	err := r.update(func(records map[string]*FaultRecord) error {
		for id, rec := range records {
			if rec.Reverted {
				delete(records, id)
				removed++
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("registry: GarbageCollect persist failed: %w", err)
	}
	return removed, nil
}

// Path returns the absolute path of the registry file on disk.
func (r *FaultRegistry) Path() string {
	return r.path
}

const (
	lockRetryInterval = 10 * time.Millisecond
	lockTimeout       = 15 * time.Second
	// lockStaleAfter is far longer than one update takes, so an older lock
	// can only belong to a process that died while holding it.
	lockStaleAfter = 10 * time.Second
)

// lockFile takes the inter-process lock that guards the registry file and
// returns the function that releases it.
func (r *FaultRegistry) lockFile() (func(), error) {
	lockPath := r.path + ".lock"
	deadline := time.Now().Add(lockTimeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = f.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		// Windows reports a permission error while another process is
		// deleting the lock file, so that case is retried as well.
		if !os.IsExist(err) && !os.IsPermission(err) {
			return nil, fmt.Errorf("registry: failed to create lock file: %w", err)
		}
		if info, statErr := os.Stat(lockPath); statErr == nil && time.Since(info.ModTime()) > lockStaleAfter {
			_ = os.Remove(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("registry: timed out waiting for lock file %s: %w", lockPath, err)
		}
		time.Sleep(lockRetryInterval)
	}
}

// update applies mutate to the current on-disk records and commits the result.
//
// The records are re-read from disk under the lock because several entropy
// processes share the file: writing back this process's own snapshot would
// drop faults another process recorded in the meantime.
func (r *FaultRegistry) update(mutate func(map[string]*FaultRecord) error) error {
	r.updateMu.Lock()
	defer r.updateMu.Unlock()

	unlock, err := r.lockFile()
	if err != nil {
		return err
	}
	defer unlock()

	records := r.readRecords()
	if err := mutate(records); err != nil {
		return err
	}
	if err := r.persist(records); err != nil {
		return err
	}

	r.mu.Lock()
	r.records = records
	r.mu.Unlock()
	return nil
}

// readRecords loads the records from disk, falling back to a copy of the
// in-memory state when the file is missing or unreadable.
func (r *FaultRegistry) readRecords() map[string]*FaultRecord {
	records := make(map[string]*FaultRecord)

	var f registryFile
	data, err := os.ReadFile(r.path)
	if err == nil {
		err = json.Unmarshal(data, &f)
	}
	if err == nil {
		for _, rec := range f.Records {
			records[rec.ID] = rec
		}
		return records
	}

	r.mu.RLock()
	defer r.mu.RUnlock()
	for id, rec := range r.records {
		cp := *rec
		records[id] = &cp
	}
	return records
}

// persist writes records to disk atomically using the write-temp → fsync →
// rename pattern, so the registry file is never left partially written after
// a crash. Callers must hold the lock file.
func (r *FaultRegistry) persist(recordsByID map[string]*FaultRecord) error {
	records := make([]*FaultRecord, 0, len(recordsByID))
	for _, rec := range recordsByID {
		records = append(records, rec)
	}

	f := registryFile{
		Version: registryVersion,
		Records: records,
	}

	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("registry: JSON marshal failed: %w", err)
	}

	// Write to a temp file alongside the real file
	tmpPath := r.path + ".tmp"
	tmpFile, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("registry: failed to open temp file for write: %w", err)
	}

	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("registry: failed to write data to temp file: %w", err)
	}

	// fsync before rename: guarantees data hits disk before the atomic rename
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("registry: fsync failed: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("registry: failed to close temp file: %w", err)
	}

	// Atomic rename: on Linux/macOS this is guaranteed to be atomic
	if err := os.Rename(tmpPath, r.path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("registry: atomic rename failed: %w", err)
	}

	// fsync the parent directory so the rename itself is durable. A rename
	// is a metadata operation on the containing directory; POSIX only
	// guarantees it survives a crash once that directory's own fsync has
	// completed — without this, a crash immediately after Rename could
	// leave the directory entry pointing at the old file on some
	// filesystems/mount options, even though Rename itself returned
	// successfully. Best-effort: some platforms (Windows) don't support
	// syncing a directory handle, so errors here are not fatal — the file
	// content itself is already fsync'd above, this only hardens the
	// rename's durability where the OS allows it.
	if dir, err := os.Open(filepath.Dir(r.path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}

	return nil
}
