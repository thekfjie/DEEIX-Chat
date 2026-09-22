package user

import (
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	domainuser "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/domain/user"
	model "github.com/DEEIX-AI/DEEIX-Chat/backend/internal/infra/persistence/models"
	"github.com/DEEIX-AI/DEEIX-Chat/backend/internal/repository"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestImpersonationTokenCanBeConsumedOnlyOnce(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "tokens.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err = db.AutoMigrate(&model.UserImpersonationToken{}); err != nil {
		t.Fatal(err)
	}
	repo := NewRepo(db)
	item := &domainuser.ImpersonationToken{TokenHash: "hash-only", ActorUserID: 1, TargetUserID: 2, ExpiresAt: time.Now().Add(time.Minute)}
	if err = repo.CreateImpersonationToken(t.Context(), item); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 5)
	var wg sync.WaitGroup
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.ConsumeImpersonationToken(t.Context(), item.TokenHash, time.Now(), "req", "127.0.0.1", "test")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	wins := 0
	for err := range results {
		if err == nil {
			wins++
		} else if !errors.Is(err, repository.ErrNotFound) {
			t.Fatal(err)
		}
	}
	if wins != 1 {
		t.Fatalf("successful consumers=%d", wins)
	}
}
