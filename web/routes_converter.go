package web

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/andreassag/morphic/internal/converter"
	"github.com/andreassag/morphic/internal/database"
	"github.com/andreassag/morphic/internal/events"
	"github.com/andreassag/morphic/internal/shared"
	"github.com/andreassag/morphic/internal/trash"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	conversionStore = shared.NewJobStore[conversionJob]()

	activeConvFilesMu sync.Mutex
	activeConvFiles   = make(map[string]string)

	// convertFileFunc and moveToTrashFunc allow tests to stub external steps deterministically.
	convertFileFunc = converter.ConvertFile
	moveToTrashFunc = trash.MoveToTrash
)

// ConversionResult stores the conversion result of a single file.
type ConversionResult struct {
	Source          string `json:"source"`
	Destination     string `json:"destination,omitempty"`
	Status          string `json:"status"` // "ok" | "error"
	Error           string `json:"error,omitempty"`
	OriginalSize    int64  `json:"original_size,omitempty"`
	NewSize         int64  `json:"new_size,omitempty"`
	OriginalSizeFmt string `json:"original_size_fmt,omitempty"`
	NewSizeFmt      string `json:"new_size_fmt,omitempty"`
	SourceDeleted   bool   `json:"source_deleted"`
	DeleteError     string `json:"delete_error,omitempty"`
	TrashPath       string `json:"trash_path,omitempty"`
}

type conversionJob struct {
	shared.Job
	mu             sync.RWMutex
	Total          int                `json:"total"`
	Completed      int                `json:"completed"`
	CurrentFile    string             `json:"current_file"`
	DeleteOriginal bool               `json:"delete_original"`
	Results        []ConversionResult `json:"results"`
	Pool           *pgxpool.Pool      `json:"-"`
}

func newConversionJob(total int, pool *pgxpool.Pool) *conversionJob {
	return &conversionJob{
		Job:     shared.NewJob(),
		Total:   total,
		Results: make([]ConversionResult, 0, total),
		Pool:    pool,
	}
}

// StartConverterCleanup starts background cleanup for conversion jobs.
func StartConverterCleanup(ctx context.Context, ttl time.Duration) {
	conversionStore.StartCleanup(ctx, ttl, func(j *conversionJob) time.Time {
		j.mu.RLock()
		defer j.mu.RUnlock()
		return j.DoneAt
	})
}

func registerConverterRoutes(r *gin.Engine, pool *pgxpool.Pool) {
	g := r.Group("/api/converter")
	{
		g.POST("/scan", handleConverterScan)
		g.GET("/formats", handleConverterFormats)
		g.GET("/active", handleConverterActive)
		g.POST("/convert", func(c *gin.Context) { handleConverterConvert(c, pool) })
		g.GET("/progress/:id", handleConverterProgress)
		g.POST("/progress/:id/cancel", handleConverterCancel)
		g.POST("/delete", func(c *gin.Context) { handleConverterDelete(c, pool) })
	}
}

func handleConverterScan(c *gin.Context) {
	var req struct {
		Folder            string   `json:"folder"`
		IncludeSubfolders *bool    `json:"include_subfolders"`
		FilterType        string   `json:"filter_type"`
		ExcludeFolders    []string `json:"exclude_folders"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	req.Folder = expandPath(req.Folder)
	if req.Folder == "" || !isAbsPath(req.Folder) || !isDir(req.Folder) {
		respondError(c, http.StatusBadRequest, "INVALID_FOLDER", "Invalid folder: "+req.Folder)
		return
	}
	includeSub := true
	if req.IncludeSubfolders != nil {
		includeSub = *req.IncludeSubfolders
	}
	filterType := req.FilterType
	if filterType != "images" && filterType != "videos" && filterType != "both" {
		filterType = "both"
	}

	result, err := converter.ScanFolder(req.Folder, includeSub, filterType, req.ExcludeFolders...)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "SCAN_FAILED", err.Error())
		return
	}
	c.JSON(http.StatusOK, result)
}

func handleConverterFormats(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"image": converter.ImageConversions,
		"video": gin.H{
			"containers": converter.VideoContainers,
		},
		"hwaccels": converter.DetectAvailableHWAccels(c.Request.Context()),
	})
}

func handleConverterConvert(c *gin.Context, pool *pgxpool.Pool) {
	var req struct {
		Files          []string `json:"files"`
		TargetExt      string   `json:"target_ext"`
		ImageTargetExt string   `json:"image_target_ext"`
		VideoTargetExt string   `json:"video_target_ext"`
		Codec          string   `json:"codec"`
		HWAccel        string   `json:"hwaccel"`
		DeleteOriginal bool     `json:"delete_original"`
		AV1CRF         *int     `json:"av1_crf"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	if len(req.Files) == 0 {
		respondError(c, http.StatusBadRequest, "MISSING_PARAMETERS", "files required")
		return
	}
	if req.TargetExt == "" && req.ImageTargetExt == "" && req.VideoTargetExt == "" {
		respondError(c, http.StatusBadRequest, "MISSING_PARAMETERS", "target_ext or image_target_ext/video_target_ext required")
		return
	}
	if req.TargetExt != "" && !converter.IsValidTargetExt(req.TargetExt) {
		respondError(c, http.StatusBadRequest, "INVALID_TARGET_EXT", "Unsupported or invalid target_ext: "+req.TargetExt)
		return
	}
	if req.ImageTargetExt != "" && !converter.IsValidTargetExt(req.ImageTargetExt) {
		respondError(c, http.StatusBadRequest, "INVALID_TARGET_EXT", "Unsupported or invalid image_target_ext: "+req.ImageTargetExt)
		return
	}
	if req.VideoTargetExt != "" && !converter.IsValidTargetExt(req.VideoTargetExt) {
		respondError(c, http.StatusBadRequest, "INVALID_TARGET_EXT", "Unsupported or invalid video_target_ext: "+req.VideoTargetExt)
		return
	}

	seen := make(map[string]struct{}, len(req.Files))
	var validatedFiles []string
	for _, f := range req.Files {
		safePath, err := shared.ValidateMediaFilePath(f)
		if err != nil {
			respondError(c, http.StatusBadRequest, "INVALID_PATH", "Invalid or unsafe file path: "+f+" ("+err.Error()+")")
			return
		}
		if _, dup := seen[safePath]; dup {
			continue
		}
		seen[safePath] = struct{}{}
		validatedFiles = append(validatedFiles, safePath)
	}
	req.Files = validatedFiles

	av1CRF := 0
	if req.AV1CRF != nil {
		av1CRF = *req.AV1CRF
	}

	job := newConversionJob(len(req.Files), pool)
	job.Status = shared.JobStatusRunning
	job.DeleteOriginal = req.DeleteOriginal

	if conflicts, conflictJobID := claimActiveConvFiles(job.ID, req.Files); len(conflicts) > 0 {
		msg := fmt.Sprintf("%d file(s) are already queued or converting in active job %s (e.g. %s)",
			len(conflicts), conflictJobID, filepath.Base(conflicts[0]))
		respondError(c, http.StatusConflict, "ACTIVE_JOB_CONFLICT", msg)
		return
	}

	conversionStore.Set(job.ID, job)

	if pool != nil {
		_ = database.CreateJob(c.Request.Context(), pool, database.JobRecord{
			ID:        job.ID,
			Type:      "conversion",
			Status:    string(job.Status),
			Progress:  0,
			Message:   "Starting batch conversion...",
			StartedAt: job.StartedAt,
		})
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	conversionStore.RegisterCancel(job.ID, bgCancel)

	go runConversion(bgCtx, job, req.Files, req.TargetExt, req.ImageTargetExt, req.VideoTargetExt, req.Codec, req.HWAccel, req.DeleteOriginal, av1CRF)

	c.JSON(http.StatusAccepted, gin.H{"job_id": job.ID})
}

type convDeleteFailure struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

func claimActiveConvFiles(jobID string, files []string) ([]string, string) {
	activeConvFilesMu.Lock()
	defer activeConvFilesMu.Unlock()

	var conflicts []string
	var firstOwner string
	for _, f := range files {
		if owner, busy := activeConvFiles[f]; busy {
			conflicts = append(conflicts, f)
			if firstOwner == "" {
				firstOwner = owner
			}
		}
	}
	if len(conflicts) > 0 {
		return conflicts, firstOwner
	}
	for _, f := range files {
		activeConvFiles[f] = jobID
	}
	return nil, ""
}

func releaseActiveConvFile(jobID, file string) {
	activeConvFilesMu.Lock()
	defer activeConvFilesMu.Unlock()
	if activeConvFiles[file] == jobID {
		delete(activeConvFiles, file)
	}
}

func releaseActiveConvFiles(jobID string, files []string) {
	activeConvFilesMu.Lock()
	defer activeConvFilesMu.Unlock()
	for _, f := range files {
		if activeConvFiles[f] == jobID {
			delete(activeConvFiles, f)
		}
	}
}

func runConversion(ctx context.Context, job *conversionJob, files []string, targetExt, imgTargetExt, vidTargetExt, codec, hwaccel string, deleteOriginal bool, av1CRF int) {
	defer func() {
		releaseActiveConvFiles(job.ID, files)
		job.mu.Lock()
		job.CurrentFile = ""
		if job.DoneAt.IsZero() {
			job.DoneAt = time.Now()
		}
		job.mu.Unlock()
	}()

	total := len(files)
	var deletedSources []string
	var deleteFailures []convDeleteFailure

	for i, source := range files {
		select {
		case <-ctx.Done():
			job.mu.Lock()
			job.Status = shared.JobStatusCancelled
			job.CurrentFile = ""
			job.DoneAt = time.Now()
			job.mu.Unlock()

			if job.Pool != nil {
				_ = database.UpdateJobStatus(context.Background(), job.Pool, job.ID, "cancelled", job.Progress, "Cancelled", "", nil)
			}
			events.DefaultBus.Publish("converter", "job_cancelled", convProgressMap(job))
			return
		default:
		}

		job.mu.Lock()
		job.CurrentFile = source
		job.Progress = float64(i) / float64(total)
		job.mu.Unlock()

		if job.Pool != nil {
			_ = database.UpdateJobProgress(ctx, job.Pool, job.ID, job.Progress, fmt.Sprintf("Converting %d of %d: %s", i+1, total, filepath.Base(source)))
		}
		events.DefaultBus.Publish("converter", "progress", convProgressMap(job))

		safeSource, err := shared.ValidateMediaFilePath(source)
		if err != nil {
			result := ConversionResult{
				Source: source,
				Status: "error",
				Error:  "invalid file path: " + err.Error(),
			}
			releaseActiveConvFile(job.ID, source)
			job.mu.Lock()
			job.Results = append(job.Results, result)
			job.Completed = i + 1
			job.Progress = float64(i+1) / float64(total)
			job.mu.Unlock()
			events.DefaultBus.Publish("converter", "progress", convProgressMap(job))
			continue
		}
		source = safeSource

		// Determine target extension for this specific file
		fileTargetExt := targetExt
		if shared.IsVideo(source) {
			if vidTargetExt != "" {
				fileTargetExt = vidTargetExt
			}
		} else {
			if imgTargetExt != "" {
				fileTargetExt = imgTargetExt
			}
		}
		if fileTargetExt == "" {
			fileTargetExt = targetExt
		}
		if fileTargetExt == "" {
			if shared.IsVideo(source) {
				fileTargetExt = ".mp4"
			} else {
				fileTargetExt = ".webp"
			}
		}

		result := ConversionResult{
			Source:        source,
			SourceDeleted: false,
		}

		origSize := int64(0)
		if info, err := os.Stat(source); err == nil {
			origSize = info.Size()
		}

		dest, err := convertFileFunc(ctx, source, fileTargetExt, codec, hwaccel, "", av1CRF)
		if err != nil {
			result.Status = "error"
			result.Error = err.Error()
		} else if info, statErr := os.Stat(dest); statErr != nil || info.Size() <= 0 {
			result.Destination = dest
			result.Status = "error"
			result.OriginalSize = origSize
			result.OriginalSizeFmt = shared.FormatFileSize(origSize)
			if statErr != nil {
				result.Error = fmt.Sprintf("converted output file missing or unreadable: %v", statErr)
			} else {
				result.Error = "converted output file is empty (0 bytes)"
			}
		} else {
			newSize := info.Size()

			result.Destination = dest
			result.Status = "ok"
			result.OriginalSize = origSize
			result.NewSize = newSize
			result.OriginalSizeFmt = shared.FormatFileSize(origSize)
			result.NewSizeFmt = shared.FormatFileSize(newSize)

			// Log conversion to audit history
			auditMetaBytes, _ := json.Marshal(map[string]interface{}{
				"source":        "converter",
				"target_ext":    fileTargetExt,
				"codec":         codec,
				"original_size": origSize,
				"new_size":      newSize,
			})
			auditEntry := database.AuditEntry{
				Operation:       "convert",
				Source:          "converter",
				OriginalPath:    source,
				DestinationPath: dest,
				FileSize:        newSize,
				Metadata:        auditMetaBytes,
				Reversible:      false,
				CreatedAt:       time.Now(),
			}
			if job.Pool != nil {
				_, _ = database.LogAction(ctx, job.Pool, auditEntry)
			} else {
				_ = trash.LogStandaloneAudit(auditEntry)
			}
			events.DefaultBus.Publish("history", "new_entry", auditEntry)

			if deleteOriginal && dest != "" {
				absSrc, errSrc := filepath.Abs(source)
				absDest, errDest := filepath.Abs(dest)
				switch {
				case errSrc != nil || errDest != nil:
					result.DeleteError = "could not resolve paths before trashing original"
					deleteFailures = append(deleteFailures, convDeleteFailure{Path: source, Error: result.DeleteError})
				case absSrc == absDest:
					result.DeleteError = "skipped deleting original: output path matches source"
					deleteFailures = append(deleteFailures, convDeleteFailure{Path: source, Error: result.DeleteError})
				default:
					auditID, trashPath, _, trashErr := moveToTrashFunc(ctx, job.Pool, source, "converter")
					if trashErr == nil {
						result.SourceDeleted = true
						result.TrashPath = trashPath
						deletedSources = append(deletedSources, source)
						events.DefaultBus.Publish("trash", "file_trashed", gin.H{
							"id":         auditID,
							"trash_path": trashPath,
							"source":     "converter",
						})
					} else {
						result.DeleteError = trashErr.Error()
						deleteFailures = append(deleteFailures, convDeleteFailure{Path: source, Error: trashErr.Error()})
						slog.Warn("converter failed to move original to trash", "file", source, "err", trashErr)
					}
				}
			}
		}

		releaseActiveConvFile(job.ID, source)
		job.mu.Lock()
		job.Results = append(job.Results, result)
		job.Completed = i + 1
		job.Progress = float64(i+1) / float64(total)
		job.mu.Unlock()

		events.DefaultBus.Publish("converter", "progress", convProgressMap(job))
	}

	job.mu.Lock()
	job.Status = shared.JobStatusDone
	job.CurrentFile = ""
	job.Progress = 1.0
	job.DoneAt = time.Now()

	successCount := 0
	failCount := 0
	var totalOrigBytes int64
	var totalNewBytes int64
	for _, res := range job.Results {
		if res.Status == "ok" {
			successCount++
			totalOrigBytes += res.OriginalSize
			totalNewBytes += res.NewSize
		} else {
			failCount++
		}
	}
	job.mu.Unlock()

	// Log summary audit operation whenever original cleanup was attempted (including failures)
	if len(deletedSources) > 0 || len(deleteFailures) > 0 {
		delStatus := "completed"
		var delSummary string
		switch {
		case len(deletedSources) > 0 && len(deleteFailures) > 0:
			delStatus = "partial"
			delSummary = fmt.Sprintf("Moved %d converted original file(s) to Safe Trash (%d failed)", len(deletedSources), len(deleteFailures))
		case len(deletedSources) == 0:
			delStatus = "failed"
			delSummary = fmt.Sprintf("Failed moving %d converted original file(s) to Safe Trash", len(deleteFailures))
		default:
			delSummary = fmt.Sprintf("Moved %d converted original file(s) to Safe Trash", len(deletedSources))
		}

		sampleFailures := deleteFailures
		if len(sampleFailures) > 20 {
			sampleFailures = sampleFailures[:20]
		}
		deleteMeta, _ := json.Marshal(map[string]interface{}{
			"source":       "converter",
			"count":        len(deletedSources),
			"failed_count": len(deleteFailures),
			"failures":     sampleFailures,
		})
		delOp := database.AuditOperation{
			Operation: "delete",
			Source:    "converter",
			Summary:   delSummary,
			ItemCount: len(deletedSources),
			Status:    delStatus,
			Metadata:  deleteMeta,
			CreatedAt: time.Now(),
		}
		if job.Pool != nil {
			_, _ = database.LogOperation(context.Background(), job.Pool, delOp)
		} else {
			_ = trash.LogStandaloneOperation(delOp)
		}
		events.DefaultBus.Publish("history", "operation_logged", delOp)
	}

	if len(job.Results) > 0 {
		status := "completed"
		if failCount > 0 && successCount > 0 {
			status = "partial"
		} else if successCount == 0 {
			status = "failed"
		} else if len(deleteFailures) > 0 {
			status = "partial"
		}

		usedExt := targetExt
		if usedExt == "" {
			if imgTargetExt != "" {
				usedExt = imgTargetExt
			}
			if vidTargetExt != "" {
				if usedExt != "" {
					usedExt += " & " + vidTargetExt
				} else {
					usedExt = vidTargetExt
				}
			}
		}

		var summary string
		if successCount > 0 {
			summary = fmt.Sprintf("Converted %d file(s) to %s (%s → %s)",
				successCount, usedExt,
				shared.FormatFileSize(totalOrigBytes),
				shared.FormatFileSize(totalNewBytes))
			if failCount > 0 {
				summary += fmt.Sprintf(" [%d failed]", failCount)
			}
			if len(deleteFailures) > 0 {
				summary += fmt.Sprintf(" [%d original trash failed]", len(deleteFailures))
			}
		} else {
			summary = fmt.Sprintf("Failed converting %d file(s) to %s", len(job.Results), usedExt)
		}

		bulkMetaBytes, _ := json.Marshal(map[string]interface{}{
			"target_ext":         usedExt,
			"codec":              codec,
			"total_files":        len(job.Results),
			"successful":         successCount,
			"failed":             failCount,
			"orig_bytes":         totalOrigBytes,
			"new_bytes":          totalNewBytes,
			"delete_original":    deleteOriginal,
			"trashed_count":      len(deletedSources),
			"trash_failed_count": len(deleteFailures),
		})

		bulkOp := database.AuditOperation{
			Operation: "convert",
			Source:    "converter",
			Summary:   summary,
			ItemCount: len(job.Results),
			TotalSize: totalNewBytes,
			Status:    status,
			Metadata:  bulkMetaBytes,
			CreatedAt: time.Now(),
		}

		if job.Pool != nil {
			_, _ = database.LogOperation(context.Background(), job.Pool, bulkOp)
		} else {
			_ = trash.LogStandaloneOperation(bulkOp)
		}
		events.DefaultBus.Publish("history", "operation_logged", bulkOp)
	}

	if job.Pool != nil {
		_ = database.UpdateJobStatus(context.Background(), job.Pool, job.ID, "done", 1.0, "Conversion completed", "", job.Results)
	}

	events.DefaultBus.Publish("converter", "job_done", convProgressMap(job))
}

func convProgressMap(job *conversionJob) map[string]interface{} {
	job.mu.RLock()
	defer job.mu.RUnlock()

	results := make([]ConversionResult, len(job.Results))
	copy(results, job.Results)

	trashedCount := 0
	trashFailedCount := 0
	for _, r := range results {
		if r.SourceDeleted {
			trashedCount++
		} else if r.DeleteError != "" {
			trashFailedCount++
		}
	}

	return map[string]interface{}{
		"id":                 job.ID,
		"status":             job.Status,
		"total":              job.Total,
		"completed":          job.Completed,
		"progress":           job.Progress,
		"current_file":       job.CurrentFile,
		"delete_original":    job.DeleteOriginal,
		"trashed_count":      trashedCount,
		"trash_failed_count": trashFailedCount,
		"results":            results,
		"error":              job.Error,
	}
}

func handleConverterActive(c *gin.Context) {
	allJobs := conversionStore.List()
	var activeJobs []*conversionJob
	for _, job := range allJobs {
		job.mu.RLock()
		status := job.Status
		job.mu.RUnlock()
		if status == shared.JobStatusRunning || status == shared.JobStatusPending {
			activeJobs = append(activeJobs, job)
		}
	}
	sort.Slice(activeJobs, func(i, j int) bool {
		return activeJobs[i].StartedAt.After(activeJobs[j].StartedAt)
	})
	respJobs := make([]map[string]interface{}, 0, len(activeJobs))
	for _, j := range activeJobs {
		respJobs = append(respJobs, convProgressMap(j))
	}
	var primary map[string]interface{}
	if len(respJobs) > 0 {
		primary = respJobs[0]
	}
	c.JSON(http.StatusOK, gin.H{
		"active": primary,
		"jobs":   respJobs,
	})
}

func handleConverterProgress(c *gin.Context) {
	id := c.Param("id")
	job, ok := conversionStore.Get(id)
	if !ok {
		respondError(c, http.StatusNotFound, "NOT_FOUND", "Job not found")
		return
	}

	c.JSON(http.StatusOK, convProgressMap(job))
}

func handleConverterDelete(c *gin.Context, pool *pgxpool.Pool) {
	var req struct {
		Files []string `json:"files"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		respondError(c, http.StatusBadRequest, "INVALID_REQUEST", err.Error())
		return
	}
	if len(req.Files) == 0 {
		respondError(c, http.StatusBadRequest, "EMPTY_FILES", "No files specified")
		return
	}

	c.JSON(http.StatusOK, executeDeleteFiles(c.Request.Context(), pool, req.Files, "converter"))
}

func handleConverterCancel(c *gin.Context) {
	id := c.Param("id")
	if !conversionStore.Cancel(id) {
		respondError(c, http.StatusNotFound, "NOT_FOUND", "Job not found")
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "cancelling"})
}
