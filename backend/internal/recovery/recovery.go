// Package recovery exports, verifies, and imports the database and object store of a local DEEIX Chat instance.
package recovery

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/sqlitevec"
	_ "github.com/mattn/go-sqlite3"
)

const (
	format         = "deeix-chat-recovery"
	databaseMember = "data/deeix.db"
	configMember   = "config/config.yaml"
	manifestMember = "manifest.json"
	pricingCache   = "admin/openrouter-model-pricing.json"
)

type Layout struct {
	Database    string
	Storage     string
	Config      string
	Compose     string
	Nginx       string
	Environment string
}

type Summary struct {
	Originals    int `json:"originals"`
	Extracted    int `json:"extracted_texts"`
	OtherObjects int `json:"other_objects"`
}

type File struct {
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type Manifest struct {
	Format    string          `json:"format"`
	Version   int             `json:"version"`
	Inventory Summary         `json:"inventory"`
	Files     map[string]File `json:"files"`
}

type objectRef struct {
	hash      string
	size      int64
	extracted bool
}

type reader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func openDB(database, mode string) (*sql.DB, error) {
	absolute, err := filepath.Abs(database)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("SQLite state must be a regular file")
	}
	sqlitevec.Register()
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(absolute),
		RawQuery: url.Values{"mode": {mode}, "_busy_timeout": {"5000"}}.Encode()}
	db, err := sql.Open("sqlite3", dsn.String())
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func hasTable(ctx context.Context, db reader, name string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)", name).Scan(&exists)
	return exists, err
}

func validMember(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\x00")
}

func references(ctx context.Context, db reader) (map[string]objectRef, error) {
	type source struct {
		table, query string
		extracted    bool
	}
	sources := []source{
		{"file_objects", "SELECT storage_path, size_bytes, sha256 FROM file_objects WHERE status='active' AND deleted_at IS NULL", false},
		{"chat_attachments", "SELECT storage_path, file_size, sha256 FROM chat_attachments WHERE status<>'deleted' AND deleted_at IS NULL AND storage_path<>''", false},
		{"file_objects", "SELECT extract_storage_path, -1, '' FROM file_objects WHERE status='active' AND deleted_at IS NULL AND extract_storage_path<>''", true},
		{"llm_model_icon_assets", "SELECT storage_path, size_bytes, sha256 FROM llm_model_icon_assets WHERE ready_at IS NOT NULL AND deleting_at IS NULL", false},
	}
	objects := make(map[string]objectRef)
	for _, source := range sources {
		exists, err := hasTable(ctx, db, source.table)
		if err != nil {
			return nil, err
		}
		if !exists {
			if source.table == "file_objects" || source.table == "chat_attachments" {
				return nil, fmt.Errorf("required object registry %s is missing", source.table)
			}
			continue
		}
		rows, err := db.QueryContext(ctx, source.query)
		if err != nil {
			return nil, err
		}
		err = mergeReferences(rows, objects, source.extracted)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", source.table, err)
		}
	}
	return objects, nil
}

func mergeReferences(rows *sql.Rows, objects map[string]objectRef, extracted bool) error {
	defer rows.Close()
	for rows.Next() {
		var name, digest string
		var size int64
		if err := rows.Scan(&name, &size, &digest); err != nil {
			return err
		}
		if !validMember(name) {
			return errors.New("invalid object key in registry")
		}
		digest = strings.ToLower(digest)
		if digest != "" {
			if raw, err := hex.DecodeString(digest); err != nil || len(raw) != sha256.Size {
				return errors.New("invalid object checksum in registry")
			}
		}
		if previous, ok := objects[name]; ok {
			if previous.extracted != extracted || (previous.size >= 0 && size >= 0 && previous.size != size) ||
				(previous.hash != "" && digest != "" && previous.hash != digest) {
				return errors.New("conflicting declarations for a shared object")
			}
			if size < 0 {
				size = previous.size
			}
			if digest == "" {
				digest = previous.hash
			}
		}
		objects[name] = objectRef{hash: digest, size: size, extracted: extracted}
	}
	return rows.Err()
}

func objectFiles(root string) (map[string]os.FileInfo, error) {
	files := make(map[string]os.FileInfo)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if !validMember(name) || !entry.Type().IsRegular() {
			return errors.New("unexpected entry in object storage")
		}
		info, err := entry.Info()
		if err == nil {
			files[name] = info
		}
		return err
	})
	return files, err
}

func keepObject(name string, refs map[string]objectRef) bool {
	if _, required := refs[name]; required {
		return true
	}
	return name != pricingCache && !strings.HasSuffix(name, ".tmp")
}

func checkReferences(refs map[string]objectRef, available map[string]File) (Summary, error) {
	var summary Summary
	for name, ref := range refs {
		file, exists := available[name]
		if !exists || (ref.size >= 0 && ref.size != file.Bytes) || (ref.hash != "" && ref.hash != file.SHA256) {
			return Summary{}, errors.New("referenced attachment or extracted text is absent or differs from its database record")
		}
		if ref.extracted {
			summary.Extracted++
		} else {
			summary.Originals++
		}
	}
	summary.OtherObjects = len(available) - len(refs)
	return summary, nil
}

func stable(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime() == after.ModTime()
}

func hashCopy(source *os.File, output string) (File, error) {
	before, err := source.Stat()
	if err != nil {
		return File{}, err
	}
	if !before.Mode().IsRegular() {
		return File{}, errors.New("recovery member must be a regular file")
	}
	hash := sha256.New()
	var writer io.Writer = hash
	var target *os.File
	if output != "" {
		if err = os.MkdirAll(filepath.Dir(output), 0o700); err != nil {
			return File{}, err
		}
		target, err = os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return File{}, err
		}
		writer = io.MultiWriter(target, hash)
	}
	n, err := io.Copy(writer, source)
	if target != nil {
		err = errors.Join(err, target.Close())
	}
	if err != nil {
		return File{}, err
	}
	return hashResult(source, before, n, hash.Sum(nil))
}

func hashResult(source *os.File, before os.FileInfo, size int64, hash []byte) (File, error) {
	after, err := source.Stat()
	if err != nil {
		return File{}, err
	}
	if !stable(before, after) || size != before.Size() {
		return File{}, errors.New("recovery input changed while reading")
	}
	return File{Bytes: size, SHA256: hex.EncodeToString(hash)}, nil
}

func fileRecord(path, destination string) (File, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return File{}, err
	}
	if !before.Mode().IsRegular() {
		return File{}, errors.New("recovery member must be a regular file")
	}
	source, err := os.Open(path)
	if err != nil {
		return File{}, err
	}
	defer source.Close()
	record, err := hashCopy(source, destination)
	if err != nil {
		return File{}, err
	}
	after, err := os.Lstat(path)
	if err != nil || !stable(before, after) {
		return File{}, errors.New("recovery input was replaced while reading")
	}
	return record, nil
}

func fileSet(layout Layout) map[string]string {
	files := map[string]string{configMember: layout.Config}
	if layout.Compose != "" {
		files["deploy/docker-compose.yml"] = layout.Compose
	}
	if layout.Nginx != "" {
		files["deploy/nginx.conf"] = layout.Nginx
	}
	if layout.Environment != "" {
		files["config/runtime.env"] = layout.Environment
	}
	return files
}

func loadObjects(root, output string, refs map[string]objectRef, baseline map[string]os.FileInfo) (map[string]File, error) {
	store, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer store.Close()
	result := make(map[string]File)
	for name, recorded := range baseline {
		if !keepObject(name, refs) {
			continue
		}
		source, err := store.Open(filepath.FromSlash(name))
		if err != nil {
			return nil, err
		}
		before, err := source.Stat()
		if err != nil || !stable(recorded, before) {
			source.Close()
			return nil, errors.New("object set changed while preparing recovery")
		}
		target := ""
		if output != "" {
			target = filepath.Join(output, filepath.FromSlash(name))
		}
		record, err := hashCopy(source, target)
		source.Close()
		if err != nil {
			return nil, err
		}
		result[name] = record
	}
	after, err := objectFiles(root)
	if err != nil {
		return nil, err
	}
	for name := range after {
		if keepObject(name, refs) && baseline[name] == nil {
			return nil, errors.New("object set changed during recovery capture")
		}
	}
	for name := range result {
		if after[name] == nil || !stable(baseline[name], after[name]) {
			return nil, errors.New("object changed during recovery capture")
		}
	}
	return result, nil
}

func Discover(ctx context.Context, layout Layout) (Summary, error) {
	db, err := openDB(layout.Database, "ro")
	if err != nil {
		return Summary{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Summary{}, err
	}
	defer tx.Rollback()
	refs, err := references(ctx, tx)
	if err != nil {
		return Summary{}, err
	}
	before, err := objectFiles(layout.Storage)
	if err != nil {
		return Summary{}, err
	}
	objects, err := loadObjects(layout.Storage, "", refs, before)
	if err != nil {
		return Summary{}, err
	}
	return checkReferences(refs, objects)
}

func snapshot(ctx context.Context, source, target string) error {
	db, err := openDB(source, "ro")
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err = db.ExecContext(ctx, "VACUUM INTO ?", target); err != nil {
		return err
	}
	if err = os.Chmod(target, 0o600); err != nil {
		return err
	}
	snapshot, err := openDB(target, "rw")
	if err != nil {
		return err
	}
	defer snapshot.Close()
	exists, err := hasTable(ctx, snapshot, "system_events")
	if err != nil || !exists {
		return err
	}
	var hasEvents bool
	if err = snapshot.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM system_events)").Scan(&hasEvents); err != nil || !hasEvents {
		return err
	}
	if _, err = snapshot.ExecContext(ctx, "DELETE FROM system_events"); err != nil {
		return err
	}
	_, err = snapshot.ExecContext(ctx, "VACUUM")
	return err
}

func checkedDatabase(ctx context.Context, path string) (map[string]objectRef, error) {
	db, err := openDB(path, "ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var result string
	if err = db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return nil, err
	}
	if result != "ok" {
		return nil, errors.New("SQLite integrity check failed")
	}
	return references(ctx, db)
}

func Export(ctx context.Context, layout Layout, destination string) (Manifest, error) {
	destination, err := filepath.Abs(destination)
	if err != nil {
		return Manifest{}, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(destination))
	if err != nil || parent != filepath.Dir(destination) {
		return Manifest{}, errors.New("use a new destination inside an existing real directory")
	}
	storage, err := filepath.EvalSymlinks(layout.Storage)
	if err != nil {
		return Manifest{}, err
	}
	storage, err = filepath.Abs(storage)
	if err != nil {
		return Manifest{}, err
	}
	relative, err := filepath.Rel(storage, destination)
	if err != nil || relative == "." || filepath.IsLocal(relative) {
		return Manifest{}, errors.New("destination must be outside live object storage")
	}

	config, err := fileRecord(layout.Config, "")
	if err != nil {
		return Manifest{}, err
	}
	baseline, err := objectFiles(storage)
	if err != nil {
		return Manifest{}, err
	}
	if err = os.Mkdir(destination, 0o700); err != nil {
		return Manifest{}, err
	}
	complete := false
	defer func() {
		if !complete {
			_ = os.RemoveAll(destination)
		}
	}()
	dbTarget := filepath.Join(destination, databaseMember)
	if err = os.MkdirAll(filepath.Dir(dbTarget), 0o700); err != nil {
		return Manifest{}, err
	}
	if err = snapshot(ctx, layout.Database, dbTarget); err != nil {
		return Manifest{}, fmt.Errorf("copy SQLite snapshot: %w", err)
	}
	refs, err := checkedDatabase(ctx, dbTarget)
	if err != nil {
		return Manifest{}, err
	}
	objects, err := loadObjects(storage, filepath.Join(destination, "storage"), refs, baseline)
	if err != nil {
		return Manifest{}, err
	}
	summary, err := checkReferences(refs, objects)
	if err != nil {
		return Manifest{}, err
	}
	files := make(map[string]File)
	for name, record := range objects {
		files["storage/"+name] = record
	}
	for name, source := range fileSet(layout) {
		files[name], err = fileRecord(source, filepath.Join(destination, name))
		if err != nil {
			return Manifest{}, err
		}
	}
	if files[configMember] != config {
		return Manifest{}, errors.New("application configuration changed during capture")
	}
	files[databaseMember], err = fileRecord(dbTarget, "")
	if err != nil {
		return Manifest{}, err
	}
	manifest := Manifest{Format: format, Version: 1, Inventory: summary, Files: files}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if err = os.WriteFile(filepath.Join(destination, manifestMember), append(data, '\n'), 0o600); err != nil {
		return Manifest{}, err
	}
	complete = true
	return manifest, nil
}

func Verify(ctx context.Context, directory string) (Manifest, error) {
	all, err := objectFiles(directory)
	if err != nil {
		return Manifest{}, err
	}
	if all[manifestMember] == nil || all[databaseMember] == nil || all[configMember] == nil {
		return Manifest{}, errors.New("recovery package is missing its manifest, configuration or SQLite database")
	}
	data, err := os.ReadFile(filepath.Join(directory, manifestMember))
	if err != nil {
		return Manifest{}, err
	}
	var manifest Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		return Manifest{}, errors.New("malformed recovery manifest")
	}
	if manifest.Format != format || manifest.Version != 1 {
		return Manifest{}, errors.New("unsupported DEEIX Chat recovery format")
	}
	delete(all, manifestMember)
	actual := make(map[string]File)
	objects := make(map[string]File)
	for name := range all {
		record, err := fileRecord(filepath.Join(directory, name), "")
		if err != nil {
			return Manifest{}, err
		}
		actual[name] = record
		if key, ok := strings.CutPrefix(name, "storage/"); ok {
			objects[key] = record
		}
	}
	if !maps.Equal(manifest.Files, actual) {
		return Manifest{}, errors.New("package file inventory or checksum differs")
	}
	refs, err := checkedDatabase(ctx, filepath.Join(directory, databaseMember))
	if err != nil {
		return Manifest{}, err
	}
	summary, err := checkReferences(refs, objects)
	if err != nil {
		return Manifest{}, err
	}
	if summary != manifest.Inventory {
		return Manifest{}, errors.New("package object counts differ")
	}
	return manifest, nil
}

func restoreRelativePath(member string) (string, error) {
	switch member {
	case databaseMember:
		return "data/deeix.db", nil
	case configMember:
		return "config.yaml", nil
	case "config/runtime.env":
		return ".env", nil
	case "deploy/docker-compose.yml":
		return "docker-compose.yml", nil
	case "deploy/nginx.conf":
		return "nginx-chat.kfjie.me.conf", nil
	}
	if strings.HasPrefix(member, "storage/") && validMember(member) {
		return member, nil
	}
	return "", fmt.Errorf("unexpected recovery member %q", member)
}

func Import(ctx context.Context, packageDir, targetDir string) (Manifest, error) {
	manifest, err := Verify(ctx, packageDir)
	if err != nil {
		return Manifest{}, err
	}
	targetDir, err = filepath.Abs(targetDir)
	if err != nil {
		return Manifest{}, err
	}
	packageAbs, err := filepath.Abs(packageDir)
	if err != nil {
		return Manifest{}, err
	}
	if targetDir == packageAbs {
		return Manifest{}, errors.New("import target must differ from source package")
	}
	created := false
	if info, err := os.Lstat(targetDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return Manifest{}, errors.New("import target must be a real directory")
		}
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return Manifest{}, err
		}
		if len(entries) != 0 {
			return Manifest{}, errors.New("import target directory must be new or empty")
		}
		if err := os.Chmod(targetDir, 0o700); err != nil {
			return Manifest{}, err
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			return Manifest{}, err
		}
		created = true
	} else {
		return Manifest{}, err
	}

	complete := false
	defer func() {
		if !complete && created {
			_ = os.RemoveAll(targetDir)
		}
	}()

	if err := os.MkdirAll(filepath.Join(targetDir, "storage"), 0o700); err != nil {
		return Manifest{}, err
	}
	for member, expected := range manifest.Files {
		rel, err := restoreRelativePath(member)
		if err != nil {
			return Manifest{}, err
		}
		src := filepath.Join(packageAbs, filepath.FromSlash(member))
		dst := filepath.Join(targetDir, filepath.FromSlash(rel))
		got, err := fileRecord(src, dst)
		if err != nil {
			return Manifest{}, err
		}
		if got != expected {
			return Manifest{}, fmt.Errorf("restored checksum mismatch for %s", member)
		}
	}
	if _, err := checkedDatabase(ctx, filepath.Join(targetDir, "data/deeix.db")); err != nil {
		return Manifest{}, err
	}
	complete = true
	return manifest, nil
}
