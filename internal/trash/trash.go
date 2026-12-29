package trash

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andreassag/morphic/internal/database"
	"github.com/andreassag/morphic/internal/shared"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultRetentionDays is the default retention period before trash purge.
const DefaultRetentionDays = 30

// GetTrashDir returns the root trash directory path.
func GetTrashDir() string {
	if dir := os.Getenv("MORPHIC_TRASH_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".morphic_trash"
	}
	return filepath.Join(home, ".morphic", "trash")
}

// GetRetentionDays returns the configured trash retention period in days.
func GetRetentionDays() int {
	if s := os.Getenv("TRASH_RETENTION_DAYS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return DefaultRetentionDays
}

// StandaloneMeta represents the metadata stored in meta.json for standalone mode.
type StandaloneMeta struct {
	ID           int64      `json:"id"`
	Operation    string     `json:"operation"`
	Source       string     `json:"source,omitempty"`
	OriginalPath string     `json:"original_path"`
	TrashPath    string     `json:"trash_path"`
	FileSize     int64      `json:"file_size"`
	CreatedAt    time.Time  `json:"created_at"`
	Reversible   bool       `json:"reversible"`
	ReversedAt   *time.Time `json:"reversed_at,omitempty"`
}

type pathLock struct {
	mu   sync.Mutex
	refs int
}

var (
	trashPathMu sync.Mutex
	trashLocks  = make(map[string]*pathLock)
)

// lockTrashPath serializes concurrent trash operations targeting the same canonical file path.
func lockTrashPath(path string) func() {
	trashPathMu.Lock()
	entry, ok := trashLocks[path]
	if !ok {
		entry = &pathLock{}
		trashLocks[path] = entry
	}
	entry.refs++
	trashPathMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		trashPathMu.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(trashLocks, path)
		}
		trashPathMu.Unlock()
	}
}

// MoveToTrash moves a file into the safe-trash store and logs an audit_log record.
func MoveToTrash(ctx context.Context, pool *pgxpool.Pool, filePath string, origin ...string) (int64, string, int64, error) {
	safePath, err := shared.ValidateSafePath(filePath)
	if err != nil {
		return 0, "", 0, fmt.Errorf("validating file path: %w", err)
	}
	filePath = safePath
	unlock := lockTrashPath(filePath)
	defer unlock()

	info, err := os.Stat(filePath)
	if err != nil {
		return 0, "", 0, fmt.Errorf("reading file info: %w", err)
	}
	if info.IsDir() {
		return 0, "", 0, fmt.Errorf("cannot trash directories: %s", filePath)
	}

	size := info.Size()
	trashBase := GetTrashDir()
	uniqueID := uuid.New().String()
	destDir := filepath.Join(trashBase, uniqueID)

	if err := os.MkdirAll(destDir, 0755); err != nil {
		return 0, "", 0, fmt.Errorf("creating trash directory: %w", err)
	}

	targetPath := filepath.Join(destDir, filepath.Base(filePath))
	relTarget, err := filepath.Rel(trashBase, targetPath)
	if err != nil || strings.HasPrefix(relTarget, "..") || strings.HasPrefix(relTarget, "/") {
		return 0, "", 0, fmt.Errorf("target path escapes trash directory: %s", targetPath)
	}

	// Try atomic rename first
	err = os.Rename(filePath, targetPath)
	if err != nil {
		// Fallback to copy + delete across mount points / devices
		if err := copyAndDelete(ctx, filePath, targetPath); err != nil {
			_ = os.RemoveAll(destDir)
			return 0, "", 0, fmt.Errorf("moving file to trash: %w", err)
		}
	}

	sourceOrigin := "dupfinder"
	if len(origin) > 0 && origin[0] != "" {
		sourceOrigin = origin[0]
	}

	meta := map[string]interface{}{
		"original_filename": filepath.Base(filePath),
		"trashed_at":        time.Now().Format(time.RFC3339),
		"source":            sourceOrigin,
	}
	metaBytes, _ := json.Marshal(meta)

	auditID, err := database.LogAction(ctx, pool, database.AuditEntry{
		Operation:    "delete",
		OriginalPath: filePath,
		TrashPath:    targetPath,
		FileSize:     size,
		Metadata:     metaBytes,
		Reversible:   true,
	})
	if err != nil {
		slog.Error("failed to record audit entry for trashed file", "path", filePath, "err", err)
	}
	if auditID == 0 {
		auditID = time.Now().UnixNano()
	}

	// Always write meta.json to destDir for resilience and standalone mode
	metaFile := StandaloneMeta{
		ID:           auditID,
		Operation:    "delete",
		Source:       sourceOrigin,
		OriginalPath: filePath,
		TrashPath:    targetPath,
		FileSize:     size,
		CreatedAt:    time.Now(),
		Reversible:   true,
	}
	if mb, err := json.MarshalIndent(metaFile, "", "  "); err == nil {
		_ = os.WriteFile(filepath.Join(destDir, "meta.json"), mb, 0644)
	}

	return auditID, targetPath, size, nil
}

// ListStandaloneTrash lists trashed files from local meta.json files when database is not available.
func ListStandaloneTrash(operation string, limit, offset int) ([]database.AuditEntry, int64, error) {
	trashDir := GetTrashDir()
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("reading trash dir: %w", err)
	}

	var all []database.AuditEntry
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaPath := filepath.Join(trashDir, e.Name(), "meta.json")
		data, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var m StandaloneMeta
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if operation != "" && m.Operation != operation {
			continue
		}
		// If listing delete operations for Safe Trash, filter out already-restored items
		if operation == "delete" && m.ReversedAt != nil {
			continue
		}
		// Also verify the physical trashed file exists on disk
		if m.TrashPath != "" {
			if _, err := os.Stat(m.TrashPath); err != nil {
				continue
			}
		}

		src := m.Source
		if src == "" {
			if m.Operation == "delete" {
				src = "dupfinder"
			} else {
				src = m.Operation
			}
		}
		metaBytes, _ := json.Marshal(map[string]interface{}{
			"original_filename": filepath.Base(m.OriginalPath),
			"source":            src,
		})

		all = append(all, database.AuditEntry{
			ID:           m.ID,
			Operation:    m.Operation,
			Source:       src,
			OriginalPath: m.OriginalPath,
			TrashPath:    m.TrashPath,
			FileSize:     m.FileSize,
			Metadata:     metaBytes,
			Reversible:   m.Reversible,
			ReversedAt:   m.ReversedAt,
			CreatedAt:    m.CreatedAt,
		})
	}

	// Also read standalone non-trash audit entries if operation is not specifically "delete"
	if operation != "delete" {
		auditDir := filepath.Join(filepath.Dir(trashDir), "audit")
		if auditEntries, err := os.ReadDir(auditDir); err == nil {
			for _, e := range auditEntries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				data, err := os.ReadFile(filepath.Join(auditDir, e.Name()))
				if err != nil {
					continue
				}
				var item database.AuditEntry
				if err := json.Unmarshal(data, &item); err != nil {
					continue
				}
				if operation != "" && item.Operation != operation {
					continue
				}
				if item.Source == "" {
					item.Source = item.Operation
				}
				all = append(all, item)
			}
		}
	}

	// Sort by CreatedAt desc
	for i := 0; i < len(all)-1; i++ {
		for j := i + 1; j < len(all); j++ {
			if all[j].CreatedAt.After(all[i].CreatedAt) {
				all[i], all[j] = all[j], all[i]
			}
		}
	}

	total := int64(len(all))
	if offset > len(all) {
		return nil, total, nil
	}
	end := offset + limit
	if limit <= 0 || end > len(all) {
		end = len(all)
	}

	return all[offset:end], total, nil
}

// LogStandaloneAudit records a non-trash audit log event (e.g. convert, sort, rename) in standalone mode.
func LogStandaloneAudit(entry database.AuditEntry) error {
	auditDir := filepath.Join(filepath.Dir(GetTrashDir()), "audit")
	if err := os.MkdirAll(auditDir, 0755); err != nil {
		return err
	}
	if entry.ID == 0 {
		entry.ID = time.Now().UnixNano()
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now()
	}
	filename := fmt.Sprintf("%d.json", entry.ID)
	data, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(auditDir, filename), data, 0644)
}

// LogStandaloneOperation records a bulk operation event in standalone mode.
func LogStandaloneOperation(op database.AuditOperation) error {
	opsDir := filepath.Join(filepath.Dir(GetTrashDir()), "operations")
	if err := os.MkdirAll(opsDir, 0755); err != nil {
		return err
	}
	if op.ID == 0 {
		op.ID = time.Now().UnixNano()
	}
	if op.CreatedAt.IsZero() {
		op.CreatedAt = time.Now()
	}
	filename := fmt.Sprintf("%d.json", op.ID)
	data, err := json.MarshalIndent(op, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(opsDir, filename), data, 0644)
}

// ListStandaloneOperations lists bulk operations in standalone mode.
func ListStandaloneOperations(operation string, limit, offset int) ([]database.AuditOperation, int64, error) {
	opsDir := filepath.Join(filepath.Dir(GetTrashDir()), "operations")
	entries, err := os.ReadDir(opsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("reading operations dir: %w", err)
	}

	var all []database.AuditOperation
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(opsDir, e.Name()))
		if err != nil {
			continue
		}
		var item database.AuditOperation
		if err := json.Unmarshal(data, &item); err != nil {
			continue
		}
		if operation != "" && item.Operation != operation {
			continue
		}
		all = append(all, item)
	}

	// Sort by CreatedAt desc
	for i := 0; i < len(all)-1; i++ {
		for j := i + 1; j < len(all); j++ {
			if all[j].CreatedAt.After(all[i].CreatedAt) {
				all[i], all[j] = all[j], all[i]
			}
		}
	}

	total := int64(len(all))
	if offset > len(all) {
		return nil, total, nil
	}
	end := offset + limit
	if limit <= 0 || end > len(all) {
		end = len(all)
	}

	return all[offset:end], total, nil
}

// ListSafeTrash returns active deleted files specifically for the Safe Trash view.
func ListSafeTrash(ctx context.Context, pool *pgxpool.Pool, limit, offset int) ([]database.AuditEntry, int64, error) {
	if pool != nil {
		entries, total, err := database.ListActiveTrash(ctx, pool, limit, offset)
		if err != nil {
			return nil, 0, err
		}
		// Filter out and clean up any stale DB entries whose trashed file no longer exists on disk
		valid := make([]database.AuditEntry, 0, len(entries))
		for _, e := range entries {
			if e.TrashPath != "" {
				if _, statErr := os.Stat(e.TrashPath); os.IsNotExist(statErr) {
					_ = database.DeleteAuditEntry(ctx, pool, e.ID)
					if total > 0 {
						total--
					}
					continue
				}
			}
			valid = append(valid, e)
		}
		return valid, total, nil
	}
	return ListStandaloneTrash("delete", limit, offset)
}

// Restore moves a trashed file back to its original location.
func Restore(ctx context.Context, pool *pgxpool.Pool, auditID int64) error {
	var entry *database.AuditEntry
	var metaDir string
	if pool != nil {
		var err error
		entry, err = database.GetAuditEntry(ctx, pool, auditID)
		if err != nil {
			return fmt.Errorf("retrieving audit entry: %w", err)
		}
	}

	// Fallback to standalone trash metadata if entry was not found in DB
	if entry == nil {
		trashDir := GetTrashDir()
		entries, err := os.ReadDir(trashDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				dir := filepath.Join(trashDir, e.Name())
				metaPath := filepath.Join(dir, "meta.json")
				data, err := os.ReadFile(metaPath)
				if err != nil {
					continue
				}
				var m StandaloneMeta
				if err := json.Unmarshal(data, &m); err != nil {
					continue
				}
				if m.ID == auditID {
					entry = &database.AuditEntry{
						ID:           m.ID,
						Operation:    m.Operation,
						OriginalPath: m.OriginalPath,
						TrashPath:    m.TrashPath,
						FileSize:     m.FileSize,
						Reversible:   m.Reversible,
						ReversedAt:   m.ReversedAt,
						CreatedAt:    m.CreatedAt,
					}
					metaDir = dir
					break
				}
			}
		}
	}

	if entry == nil {
		return fmt.Errorf("audit entry %d not found", auditID)
	}
	if !entry.Reversible || entry.ReversedAt != nil {
		return fmt.Errorf("action %d is already reversed or not reversible", auditID)
	}
	if entry.TrashPath == "" {
		return fmt.Errorf("no trash path recorded for action %d", auditID)
	}

	// Verify trash file exists
	if _, err := os.Stat(entry.TrashPath); err != nil {
		return fmt.Errorf("trashed file not found at %s: %w", entry.TrashPath, err)
	}

	// Ensure destination directory exists
	origDir := filepath.Dir(entry.OriginalPath)
	if err := os.MkdirAll(origDir, 0755); err != nil {
		return fmt.Errorf("creating destination directory: %w", err)
	}

	// Move file back
	err := os.Rename(entry.TrashPath, entry.OriginalPath)
	if err != nil {
		if err := copyAndDelete(ctx, entry.TrashPath, entry.OriginalPath); err != nil {
			return fmt.Errorf("restoring file: %w", err)
		}
	}

	// Remove the UUID trash directory containing this item
	trashParentDir := filepath.Dir(entry.TrashPath)
	if metaDir != "" {
		_ = os.RemoveAll(metaDir)
	}
	if trashParentDir != "" && trashParentDir != GetTrashDir() {
		_ = os.RemoveAll(trashParentDir)
	}

	// Mark action as reversed in database if pool is available
	if pool != nil {
		if err := database.MarkActionReversed(ctx, pool, auditID); err != nil {
			return fmt.Errorf("updating audit record: %w", err)
		}
	}

	return nil
}

// DeleteItem permanently removes a trashed item by audit ID.
func DeleteItem(ctx context.Context, pool *pgxpool.Pool, auditID int64) (int64, error) {
	var entry *database.AuditEntry
	var targetDir string

	if pool != nil {
		var err error
		entry, err = database.GetAuditEntry(ctx, pool, auditID)
		if err != nil {
			return 0, fmt.Errorf("retrieving audit entry %d: %w", auditID, err)
		}
	}

	trashDir := GetTrashDir()
	if entry == nil {
		entries, err := os.ReadDir(trashDir)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() {
					continue
				}
				dir := filepath.Join(trashDir, e.Name())
				metaPath := filepath.Join(dir, "meta.json")
				data, err := os.ReadFile(metaPath)
				if err != nil {
					continue
				}
				var m StandaloneMeta
				if err := json.Unmarshal(data, &m); err == nil && m.ID == auditID {
					entry = &database.AuditEntry{
						ID:           m.ID,
						Operation:    m.Operation,
						OriginalPath: m.OriginalPath,
						TrashPath:    m.TrashPath,
						FileSize:     m.FileSize,
					}
					targetDir = dir
					break
				}
			}
		}
	}

	if entry == nil {
		return 0, fmt.Errorf("trash item %d not found", auditID)
	}

	if targetDir == "" && entry.TrashPath != "" {
		targetDir = filepath.Dir(entry.TrashPath)
	}

	var freedBytes int64
	if targetDir != "" && targetDir != trashDir {
		_ = filepath.Walk(targetDir, func(path string, f os.FileInfo, err error) error {
			if err == nil && f != nil && !f.IsDir() {
				if !strings.HasSuffix(f.Name(), "meta.json") {
					freedBytes += f.Size()
				}
			}
			return nil
		})
		_ = os.RemoveAll(targetDir)
	}

	if freedBytes == 0 && entry.FileSize > 0 {
		freedBytes = entry.FileSize
	}

	if pool != nil {
		_ = database.DeleteAuditEntry(ctx, pool, auditID)
	}

	return freedBytes, nil
}

// EmptyTrash permanently deletes all items currently in Safe Trash.
func EmptyTrash(ctx context.Context, pool *pgxpool.Pool) (int, int64, error) {
	trashDir := GetTrashDir()
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		if os.IsNotExist(err) {
			if pool != nil {
				_ = database.DeleteAllActiveTrashEntries(ctx, pool)
			}
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("reading trash directory: %w", err)
	}

	deletedCount := 0
	freedBytes := int64(0)

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		itemPath := filepath.Join(trashDir, e.Name())
		_ = filepath.Walk(itemPath, func(path string, f os.FileInfo, err error) error {
			if err == nil && f != nil && !f.IsDir() {
				if !strings.HasSuffix(f.Name(), "meta.json") {
					freedBytes += f.Size()
					deletedCount++
				}
			}
			return nil
		})
		_ = os.RemoveAll(itemPath)
	}

	if pool != nil {
		_ = database.DeleteAllActiveTrashEntries(ctx, pool)
	}

	return deletedCount, freedBytes, nil
}

// PurgeExpired deletes trashed files older than retentionDays. If retentionDays < 0, uses configured default.
func PurgeExpired(ctx context.Context, pool *pgxpool.Pool, retentionDays int) (int, int64, error) {
	if retentionDays < 0 {
		retentionDays = GetRetentionDays()
	}

	trashDir := GetTrashDir()
	entries, err := os.ReadDir(trashDir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("reading trash directory: %w", err)
	}

	cutoff := time.Now().AddDate(0, 0, -retentionDays)
	purgedCount := 0
	freedBytes := int64(0)
	var purgedTrashPaths []string

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		itemPath := filepath.Join(trashDir, e.Name())

		itemTime := time.Time{}
		metaPath := filepath.Join(itemPath, "meta.json")
		if data, err := os.ReadFile(metaPath); err == nil {
			var m StandaloneMeta
			if json.Unmarshal(data, &m) == nil && !m.CreatedAt.IsZero() {
				itemTime = m.CreatedAt
			}
		}

		if itemTime.IsZero() {
			if info, err := e.Info(); err == nil {
				itemTime = info.ModTime()
			}
		}

		if retentionDays == 0 || (!itemTime.IsZero() && itemTime.Before(cutoff)) {
			// Walk directory to sum size and delete, excluding meta.json
			_ = filepath.Walk(itemPath, func(path string, f os.FileInfo, err error) error {
				if err == nil && f != nil && !f.IsDir() {
					if !strings.HasSuffix(f.Name(), "meta.json") {
						freedBytes += f.Size()
						purgedCount++
						purgedTrashPaths = append(purgedTrashPaths, path)
					}
				}
				return nil
			})
			_ = os.RemoveAll(itemPath)
		}
	}

	if pool != nil && len(purgedTrashPaths) > 0 {
		_ = database.DeleteAuditEntriesByTrashPaths(ctx, pool, purgedTrashPaths)
	}

	return purgedCount, freedBytes, nil
}

// StartAutoPurge starts a daily background goroutine to clean expired trash.
func StartAutoPurge(ctx context.Context, pool *pgxpool.Pool) {
	go func() {
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				count, freed, err := PurgeExpired(ctx, pool, GetRetentionDays())
				if err != nil {
					slog.Warn("trash autopurge error", "err", err)
				} else if count > 0 {
					slog.Info("trash autopurge cleaned files", "count", count, "freed_bytes", freed)
				}
			}
		}
	}()
}

const (
	// Keep chunks below WSL2 9p default msize (65536) and avoid kernel copy_file_range
	// page allocation failures (ENOMEM) across mount points.
	trashCopyChunkSize    = 32 * 1024
	maxCopyChunkRetries   = 5
	maxTotalCopyRetries   = 32
	defaultCopyRetryDelay = 50 * time.Millisecond
)

type copyReadSeeker interface {
	io.ReadSeeker
	io.Closer
}

func isTransientCopyErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ENOMEM) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.EINTR)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func writeAllResilient(ctx context.Context, out io.Writer, data []byte, backoffBase time.Duration) error {
	retries := 0
	for len(data) > 0 {
		n, err := out.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err == nil {
			retries = 0
			continue
		}
		if !isTransientCopyErr(err) || retries >= maxCopyChunkRetries {
			return err
		}
		retries++
		if sleepErr := sleepWithContext(ctx, backoffBase*time.Duration(1<<(retries-1))); sleepErr != nil {
			return sleepErr
		}
	}
	return nil
}

func copyChunksResilient(ctx context.Context, openSrc func() (copyReadSeeker, error), out io.Writer, backoffBase time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	in, err := openSrc()
	if err != nil {
		return err
	}
	defer func() {
		if in != nil {
			_ = in.Close()
		}
	}()

	buf := make([]byte, trashCopyChunkSize)
	var offset int64
	consecutiveRetries := 0
	totalRetries := 0

	for {
		n, readErr := in.Read(buf)
		if n > 0 {
			if err := writeAllResilient(ctx, out, buf[:n], backoffBase); err != nil {
				return err
			}
			offset += int64(n)
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr == nil {
			consecutiveRetries = 0
			continue
		}
		if !isTransientCopyErr(readErr) || consecutiveRetries >= maxCopyChunkRetries || totalRetries >= maxTotalCopyRetries {
			return readErr
		}
		consecutiveRetries++
		totalRetries++
		if err := sleepWithContext(ctx, backoffBase*time.Duration(1<<(consecutiveRetries-1))); err != nil {
			return err
		}
		// Reopen the source handle after repeated failures to clear wedged kernel/9p buffers.
		if consecutiveRetries >= 2 {
			_ = in.Close()
			in = nil
			reopened, openErr := openSrc()
			if openErr != nil {
				return openErr
			}
			in = reopened
		}
		if _, seekErr := in.Seek(offset, io.SeekStart); seekErr != nil {
			return seekErr
		}
	}
}

func copyAndDelete(ctx context.Context, src, dst string) error {
	safeSrc, err := shared.ValidateSafePath(src)
	if err != nil {
		return fmt.Errorf("validating source path: %w", err)
	}
	safeDst, err := shared.ValidateSafePath(dst)
	if err != nil {
		return fmt.Errorf("validating destination path: %w", err)
	}

	out, err := os.Create(safeDst)
	if err != nil {
		return err
	}
	outClosed := false
	defer func() {
		if !outClosed {
			_ = out.Close()
		}
	}()

	err = copyChunksResilient(ctx, func() (copyReadSeeker, error) {
		return os.Open(safeSrc)
	}, out, defaultCopyRetryDelay)
	if err != nil {
		_ = out.Close()
		outClosed = true
		_ = os.Remove(safeDst)
		return err
	}

	// Ensure flushed write buffers succeed before deleting the source file.
	if err := out.Close(); err != nil {
		outClosed = true
		_ = os.Remove(safeDst)
		return err
	}
	outClosed = true

	if err := os.Remove(safeSrc); err != nil {
		_ = os.Remove(safeDst)
		return err
	}
	return nil
}
