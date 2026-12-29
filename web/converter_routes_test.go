package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andreassag/morphic/internal/trash"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
)

func setupInternalRouter(t *testing.T) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r, err := SetupRouter(context.Background(), nil)
	if err != nil {
		t.Fatalf("SetupRouter failed: %v", err)
	}
	return r
}

func waitForConversionDone(t *testing.T, r *gin.Engine, jobID string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest("GET", "/api/converter/progress/"+jobID, nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("progress %s returned %d: %s", jobID, w.Code, w.Body.String())
		}
		var payload map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode progress failed: %v", err)
		}
		status, _ := payload["status"].(string)
		if status == "done" || status == "cancelled" {
			return payload
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for job %s to complete", jobID)
	return nil
}

func TestConverter_ActiveConflictAndDiscovery(t *testing.T) {
	t.Setenv("MORPHIC_TRASH_DIR", t.TempDir())
	r := setupInternalRouter(t)

	workDir := t.TempDir()
	src1 := filepath.Join(workDir, "video1.mp4")
	src2 := filepath.Join(workDir, "video2.mp4")
	if err := os.WriteFile(src1, []byte("original-video-1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("original-video-2"), 0o644); err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	origConvert := convertFileFunc
	t.Cleanup(func() { convertFileFunc = origConvert })
	convertFileFunc = func(ctx context.Context, src, targetExt, codec, hwaccel, outputDir string, av1CRF int) (string, error) {
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		dest := src[:len(src)-len(filepath.Ext(src))] + "_converted" + targetExt
		if err := os.WriteFile(dest, []byte("converted-output"), 0o644); err != nil {
			return "", err
		}
		return dest, nil
	}

	// Start first job converting src1.
	body1, _ := json.Marshal(map[string]interface{}{
		"files":           []string{src1, src1}, // includes duplicate input path
		"video_target_ext": ".mp4",
		"codec":           "av1",
		"delete_original": true,
	})
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/converter/convert", bytes.NewReader(body1))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("first convert returned %d, want 202: %s", w.Code, w.Body.String())
	}
	var startResp struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &startResp)
	if startResp.JobID == "" {
		t.Fatal("expected non-empty job_id")
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first conversion did not start")
	}

	// Verify GET /api/converter/active returns the running job.
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("GET", "/api/converter/active", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/converter/active returned %d: %s", w.Code, w.Body.String())
	}
	var activeResp struct {
		Active map[string]interface{}   `json:"active"`
		Jobs   []map[string]interface{} `json:"jobs"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &activeResp)
	if activeResp.Active == nil || activeResp.Active["id"] != startResp.JobID {
		t.Fatalf("expected active job %s, got %#v", startResp.JobID, activeResp.Active)
	}
	if total, _ := activeResp.Active["total"].(float64); total != 1 {
		t.Errorf("expected deduplicated total=1, got %v", total)
	}

	// Overlapping request for src1 MUST be rejected with 409 Conflict.
	overlapBody, _ := json.Marshal(map[string]interface{}{
		"files":           []string{src1},
		"video_target_ext": ".mp4",
		"codec":           "av1",
		"delete_original": true,
	})
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("POST", "/api/converter/convert", bytes.NewReader(overlapBody))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("overlapping convert returned %d, want 409 Conflict: %s", w.Code, w.Body.String())
	}

	// Non-overlapping file src2 CAN still be started concurrently.
	body2, _ := json.Marshal(map[string]interface{}{
		"files":           []string{src2},
		"video_target_ext": ".mp4",
		"codec":           "av1",
		"delete_original": false,
	})
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("POST", "/api/converter/convert", bytes.NewReader(body2))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("non-overlapping convert returned %d, want 202: %s", w.Code, w.Body.String())
	}
	var startResp2 struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &startResp2)

	releaseOnce.Do(func() { close(release) })

	done1 := waitForConversionDone(t, r, startResp.JobID)
	done2 := waitForConversionDone(t, r, startResp2.JobID)

	if trashed, _ := done1["trashed_count"].(float64); trashed != 1 {
		t.Errorf("expected trashed_count=1 for job 1, got %v", done1["trashed_count"])
	}
	if _, err := os.Stat(src1); !os.IsNotExist(err) {
		t.Errorf("expected src1 to be moved to Safe Trash")
	}
	if _, err := os.Stat(src2); err != nil {
		t.Errorf("expected src2 to stay on disk with delete_original=false, err=%v", err)
	}
	if trashed2, _ := done2["trashed_count"].(float64); trashed2 != 0 {
		t.Errorf("expected trashed_count=0 for job 2, got %v", done2["trashed_count"])
	}

	// Ensure finished jobs are no longer reported active and locks were released.
	w = httptest.NewRecorder()
	req, _ = http.NewRequest("GET", "/api/converter/active", nil)
	r.ServeHTTP(w, req)
	_ = json.Unmarshal(w.Body.Bytes(), &activeResp)
	if len(activeResp.Jobs) != 0 {
		t.Errorf("expected 0 active jobs after completion, got %d", len(activeResp.Jobs))
	}
	activeConvFilesMu.Lock()
	leftoverLocks := len(activeConvFiles)
	activeConvFilesMu.Unlock()
	if leftoverLocks != 0 {
		t.Errorf("expected activeConvFiles to be empty, got %d", leftoverLocks)
	}
}

func TestConverter_ZeroOutputAndDeleteFailureReporting(t *testing.T) {
	origConvert := convertFileFunc
	t.Cleanup(func() { convertFileFunc = origConvert })

	t.Run("missing or empty converted output is marked error and original kept", func(t *testing.T) {
		t.Setenv("MORPHIC_TRASH_DIR", t.TempDir())
		r := setupInternalRouter(t)

		dir := t.TempDir()
		emptyDestSrc := filepath.Join(dir, "clip_zero.mp4")
		missingDestSrc := filepath.Join(dir, "clip_missing.mp4")
		_ = os.WriteFile(emptyDestSrc, []byte("source-zero"), 0o644)
		_ = os.WriteFile(missingDestSrc, []byte("source-missing"), 0o644)

		convertFileFunc = func(_ context.Context, src, targetExt, _, _, _ string, _ int) (string, error) {
			dest := src[:len(src)-len(filepath.Ext(src))] + "_converted" + targetExt
			if src == emptyDestSrc {
				_ = os.WriteFile(dest, nil, 0o644) // 0 bytes
			}
			// missingDestSrc returns a path that does not exist on disk
			return dest, nil
		}

		body, _ := json.Marshal(map[string]interface{}{
			"files":           []string{emptyDestSrc, missingDestSrc},
			"video_target_ext": ".mp4",
			"codec":           "av1",
			"delete_original": true,
		})
		w := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/api/converter/convert", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("POST /api/converter/convert returned %d: %s", w.Code, w.Body.String())
		}
		var startResp struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &startResp)

		done := waitForConversionDone(t, r, startResp.JobID)
		resultsRaw, _ := done["results"].([]interface{})
		if len(resultsRaw) != 2 {
			t.Fatalf("expected 2 results, got %d", len(resultsRaw))
		}
		for _, item := range resultsRaw {
			m := item.(map[string]interface{})
			if m["status"] != "error" {
				t.Errorf("expected status=error for %v, got %v", m["source"], m["status"])
			}
			if deleted, _ := m["source_deleted"].(bool); deleted {
				t.Errorf("expected source_deleted=false for %v", m["source"])
			}
		}
		if _, err := os.Stat(emptyDestSrc); err != nil {
			t.Errorf("expected %s to remain on disk: %v", emptyDestSrc, err)
		}
		if _, err := os.Stat(missingDestSrc); err != nil {
			t.Errorf("expected %s to remain on disk: %v", missingDestSrc, err)
		}
	})

	t.Run("trash failure sets DeleteError and logs failed delete operation", func(t *testing.T) {
		trashDir := t.TempDir()
		t.Setenv("MORPHIC_TRASH_DIR", trashDir)

		origTrash := moveToTrashFunc
		t.Cleanup(func() { moveToTrashFunc = origTrash })
		moveToTrashFunc = func(_ context.Context, _ *pgxpool.Pool, path string, _ ...string) (int64, string, int64, error) {
			return 0, "", 0, fmt.Errorf("moving file to trash: read %s: %w", path, syscall.ENOMEM)
		}

		r := setupInternalRouter(t)
		dir := t.TempDir()
		src := filepath.Join(dir, "fail_trash.mp4")
		_ = os.WriteFile(src, []byte("original-content"), 0o644)

		convertFileFunc = func(_ context.Context, s, targetExt, _, _, _ string, _ int) (string, error) {
			dest := fmt.Sprintf("%s_converted%s", s[:len(s)-len(filepath.Ext(s))], targetExt)
			if err := os.WriteFile(dest, []byte("valid-converted-bytes"), 0o644); err != nil {
				return "", err
			}
			return dest, nil
		}

		body, _ := json.Marshal(map[string]interface{}{
			"files":           []string{src},
			"video_target_ext": ".mp4",
			"codec":           "av1",
			"delete_original": true,
		})
		w := httptest.NewRecorder()
		req, _ := http.NewRequest("POST", "/api/converter/convert", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		if w.Code != http.StatusAccepted {
			t.Fatalf("POST /api/converter/convert returned %d: %s", w.Code, w.Body.String())
		}
		var startResp struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &startResp)

		done := waitForConversionDone(t, r, startResp.JobID)
		if failedCount, _ := done["trash_failed_count"].(float64); failedCount != 1 {
			t.Errorf("expected trash_failed_count=1, got %v", done["trash_failed_count"])
		}
		resultsRaw, _ := done["results"].([]interface{})
		if len(resultsRaw) != 1 {
			t.Fatalf("expected 1 result, got %d", len(resultsRaw))
		}
		res := resultsRaw[0].(map[string]interface{})
		if res["status"] != "ok" {
			t.Errorf("expected conversion status=ok, got %v", res["status"])
		}
		if deleted, _ := res["source_deleted"].(bool); deleted {
			t.Errorf("expected source_deleted=false on trash error")
		}
		delErr, _ := res["delete_error"].(string)
		if !strings.Contains(delErr, syscall.ENOMEM.Error()) {
			t.Errorf("expected delete_error containing %q, got %q", syscall.ENOMEM.Error(), delErr)
		}
		if _, err := os.Stat(src); err != nil {
			t.Errorf("expected original %s to remain on disk when trash fails: %v", src, err)
		}

		ops, _, err := trash.ListStandaloneOperations("delete", 20, 0)
		if err != nil {
			t.Fatalf("ListStandaloneOperations failed: %v", err)
		}
		foundDeleteOp := false
		for _, op := range ops {
			if op.Operation == "delete" && op.Source == "converter" {
				foundDeleteOp = true
				if op.Status != "failed" {
					t.Errorf("expected delete operation status=failed, got %q (summary=%q)", op.Status, op.Summary)
				}
			}
		}
		if !foundDeleteOp {
			t.Errorf("expected a failed delete audit_operation entry to be recorded, got ops=%#v", ops)
		}
	})
}
