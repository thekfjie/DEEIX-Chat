package recovery

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/objectstore"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/sqlitevec"
)

func TestSQLiteWALAndObjectsRestoreTogether(t *testing.T) {
	dir := t.TempDir()
	layout := Layout{Database: filepath.Join(dir, "live.db"), Storage: filepath.Join(dir, "objects"),
		Config: filepath.Join(dir, "config.yaml")}
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(layout.Config, "database:\n  driver: sqlite\n")
	sqlitevec.Register()
	db, err := sql.Open("sqlite3", layout.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec("PRAGMA journal_mode=WAL; " +
		"CREATE TABLE chat_messages (body TEXT); " +
		"CREATE TABLE system_events (message TEXT); INSERT INTO system_events VALUES ('transient'); " +
		"CREATE TABLE file_objects (storage_path TEXT, size_bytes INTEGER, sha256 TEXT, status TEXT, deleted_at TEXT, extract_storage_path TEXT); " +
		"CREATE TABLE chat_attachments (storage_path TEXT, file_size INTEGER, sha256 TEXT, status TEXT, deleted_at TEXT); " +
		"CREATE TABLE llm_model_icon_assets (storage_path TEXT, size_bytes INTEGER, sha256 TEXT, ready_at TEXT, deleting_at TEXT); " +
		"CREATE VIRTUAL TABLE file_chunk_vectors USING vec0(embedding float[4]); " +
		"INSERT INTO file_chunk_vectors (embedding) VALUES ('[1,0,0,0]'); " +
		"INSERT INTO chat_messages VALUES ('This message was committed to WAL'); " +
		"INSERT INTO file_objects VALUES ('user/original', 4, '', 'active', NULL, '.extracts/legacy.txt'); " +
		"INSERT INTO chat_attachments VALUES ('user/original', 4, '', 'active', NULL); " +
		"INSERT INTO file_objects VALUES ('user/deleted', 9, '', 'deleted', 'yesterday', ''); " +
		"INSERT INTO llm_model_icon_assets VALUES ('model-icons/logo.png', 4, '', 'today', NULL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE file_objects SET sha256=? WHERE storage_path='user/original'", fmt.Sprintf("%x", sha256.Sum256([]byte("file")))); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(layout.Storage, "user/original"), "file")
	write(filepath.Join(layout.Storage, ".extracts/legacy.txt"), "previously extracted")
	write(filepath.Join(layout.Storage, "model-icons/logo.png"), "icon")
	write(filepath.Join(layout.Storage, "moderation/pending.png"), "pending")
	write(filepath.Join(layout.Storage, pricingCache), "rebuildable")
	write(filepath.Join(layout.Storage, "user/upload.tmp"), "partial")
	out := filepath.Join(dir, "portable")
	got, err := Export(t.Context(), layout, out)
	if err != nil {
		t.Fatal(err)
	}
	if got.Inventory != (Summary{Originals: 2, Extracted: 1, OtherObjects: 1}) {
		t.Fatalf("unexpected inventory %+v", got.Inventory)
	}
	if _, err = Verify(t.Context(), out); err != nil {
		t.Fatal(err)
	}
	importedDir := filepath.Join(dir, "imported-target")
	if _, err = Import(t.Context(), out, importedDir); err != nil {
		t.Fatal(err)
	}
	restored, err := openDB(filepath.Join(importedDir, "data/deeix.db"), "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var body string
	if err = restored.QueryRow("SELECT body FROM chat_messages").Scan(&body); err != nil || body != "This message was committed to WAL" {
		t.Fatalf("restored message: %q, %v", body, err)
	}
	var vectorCount int
	if err = restored.QueryRow("SELECT COUNT(*) FROM file_chunk_vectors").Scan(&vectorCount); err != nil || vectorCount != 1 {
		t.Fatalf("restored vector count %d, %v", vectorCount, err)
	}
	var eventCount int
	if err = restored.QueryRow("SELECT COUNT(*) FROM system_events").Scan(&eventCount); err != nil || eventCount != 0 {
		t.Fatalf("restored operational events %d, %v", eventCount, err)
	}
	store := objectstore.NewLocal(filepath.Join(importedDir, "storage"))
	r, _, err := store.Open(t.Context(), ".extracts/legacy.txt")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if got.Files["storage/"+pricingCache].Bytes != 0 || got.Files["storage/user/upload.tmp"].Bytes != 0 {
		t.Fatal("included cache or temporary data")
	}
	write(filepath.Join(out, "storage/user/original"), "oops")
	if _, err := Verify(t.Context(), out); err == nil {
		t.Fatal("tampered original unexpectedly passed")
	}
	if err := os.Remove(filepath.Join(layout.Storage, ".extracts/legacy.txt")); err != nil {
		t.Fatal(err)
	}
	incomplete := filepath.Join(dir, "missing-extraction")
	if _, err := Export(t.Context(), layout, incomplete); err == nil {
		t.Fatal("missing extraction unexpectedly exported")
	}
	if _, err := os.Stat(incomplete); !os.IsNotExist(err) {
		t.Fatal("incomplete bundle is still present")
	}
}
