//go:build unix

package nutrition

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const backupOriginalOptIn = "LATELY_TEST_LINKED_BACKUP_RESTORE"

// A fixed synthetic pixel keeps the digest independent of the PNG encoder.
const backupOriginalPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1PeAAAADElEQVR4nGOIczIEAAHTANKFtlBYAAAAAElFTkSuQmCC"

type backupTestOriginal struct {
	data        []byte
	imageDigest string
	python      string
}

func TestPostgresBackupRestoreWithOriginal(t *testing.T) {
	if os.Getenv(backupOriginalOptIn) != "1" {
		t.Skip("set " + backupOriginalOptIn + "=1 to verify PostgreSQL and the synthetic original together")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required for the linked backup rehearsal: %v", err)
	}
	data, err := base64.StdEncoding.DecodeString(backupOriginalPNG)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		t.Fatalf("decode synthetic PNG: %v", err)
	}
	digest := sha256.Sum256(data)
	runPostgresBackupRestore(t, &backupTestOriginal{data: data, imageDigest: hex.EncodeToString(digest[:]), python: python})
}

func writeBackupOriginalExport(t *testing.T, directory, mealID string, original backupTestOriginal) string {
	t.Helper()
	const attachmentID, name, mediaType = "backup-package-image", "package.png", "image/png"
	content, err := json.Marshal(map[string]any{
		"schema_version": 1, "scope": "all", "includes": map[string]bool{"originals": true},
		"tables": map[string]any{
			"records": []any{map[string]any{"id": mealID, "kind": "meal", "active": 1}},
			"private_attachments": []any{map[string]any{
				"id": attachmentID, "target_kind": "record", "target_id": mealID, "name": name, "mime_type": mediaType,
				"byte_count": len(original.data), "sha256": original.imageDigest,
			}},
		},
		"attachments": []any{map[string]any{
			"id": attachmentID, "name": name, "mime_type": mediaType, "sha256": original.imageDigest,
			"base64": base64.StdEncoding.EncodeToString(original.data),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "original.json")
	if err := os.WriteFile(path, content, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func verifyRestoredBackupOriginal(t *testing.T, ctx context.Context, workDir, exportPath string, original backupTestOriginal, mealID, imageDigest string) float64 {
	t.Helper()
	content, err := os.ReadFile(exportPath)
	if err != nil {
		t.Fatal(err)
	}
	var export struct {
		Tables struct {
			Metadata []struct {
				TargetID  string `json:"target_id"`
				Digest    string `json:"sha256"`
				ByteCount int    `json:"byte_count"`
			} `json:"private_attachments"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(content, &export); err != nil || len(export.Tables.Metadata) != 1 {
		t.Fatalf("read synthetic original metadata: %v", err)
	}
	metadata := export.Tables.Metadata[0]
	if metadata.TargetID != mealID || metadata.Digest != imageDigest || metadata.ByteCount != len(original.data) {
		t.Fatal("synthetic original does not match the restored meal, label digest or original size")
	}

	script, err := filepath.Abs("../../scripts/rehearse_attachment_import.py")
	if err != nil {
		t.Fatal(err)
	}
	pythonCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	command := exec.CommandContext(pythonCtx, original.python, "-B", "-s", script, exportPath, "--verify-backup-restore")
	command.Dir = workDir
	command.Env = []string{"LC_ALL=C", "TMPDIR=" + workDir}
	command.WaitDelay = 5 * time.Second
	output, err := command.Output()
	if err != nil {
		t.Fatalf("rehearse original in SQLite: %v", err)
	}
	var report struct {
		SchemaVersion        int      `json:"schema_version"`
		Scope                string   `json:"scope"`
		StoredFiles          int      `json:"stored_files"`
		StoredLinks          int      `json:"stored_links"`
		VerifiedBytes        int      `json:"verified_bytes"`
		IdempotentReplay     bool     `json:"idempotent_replay"`
		VerifiedAfterReopen  bool     `json:"verified_after_reopen"`
		VerifiedAfterRestore bool     `json:"verified_after_restore"`
		RestoreAndVerifyMS   *float64 `json:"restore_and_verify_ms"`
	}
	if err := json.Unmarshal(output, &report); err != nil || report.SchemaVersion != 1 || report.Scope != "all" ||
		report.StoredFiles != 1 || report.StoredLinks != 1 || report.VerifiedBytes != len(original.data) ||
		!report.IdempotentReplay || !report.VerifiedAfterReopen || !report.VerifiedAfterRestore ||
		report.RestoreAndVerifyMS == nil || *report.RestoreAndVerifyMS < 0 {
		t.Fatalf("unexpected SQLite rehearsal report: %v", err)
	}
	return *report.RestoreAndVerifyMS
}
