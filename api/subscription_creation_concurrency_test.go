package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sublink/models"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func quotaTestDB(t *testing.T) (*gorm.DB, string) {
	t.Helper()
	dir := t.TempDir()
	dsn := filepath.Join(dir, "subscriptions.db") + "?_pragma=busy_timeout(250)"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := db.AutoMigrate(&models.Node{}, &models.RelayRoute{}, &models.Subcription{}, &models.SubscriptionCreation{}, &models.SubscriptionQuota{}, &models.SubscriptionClientBinding{}); err != nil {
		t.Fatal(err)
	}
	previousDB := models.DB
	models.DB = db
	t.Cleanup(func() { models.DB = previousDB })
	return db, dir
}

func useQuotaTestConfig(t *testing.T, dir string) {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "db"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "db", "config.yaml"), []byte("jwt_secret: isolated-concurrency-test-secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(cwd); err != nil {
			t.Error(err)
		}
	})
}

func TestSubscriptionCreationConflictAfterSQLiteLock(t *testing.T) {
	db, dir := quotaTestDB(t)
	useQuotaTestConfig(t, dir)
	if err := db.Create(&models.Node{Name: "test-node"}).Error; err != nil {
		t.Fatal(err)
	}
	locked := make(chan struct{}, 2)
	if err := db.Callback().Query().After("gorm:query").Register("test:observe_sqlite_lock", func(tx *gorm.DB) {
		if !isSubscriptionCreationLock(tx.Error) {
			return
		}
		select {
		case locked <- struct{}{}:
		default:
		}
	}); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sqlDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(context.Background(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(context.Background(), "ROLLBACK")

	key := strings.Repeat("a", 32)
	results := make(chan *httptest.ResponseRecorder, 2)
	start := make(chan struct{})
	for _, name := range []string{"first", "second"} {
		go func(name string) {
			<-start
			body := url.Values{"creation_key": {key}, "name": {name}, "nodes": {"test-node"}, "config": {"{}"}}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/add", strings.NewReader(body.Encode()))
			c.Request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			SubAdd(c)
			results <- rec
		}(name)
	}
	close(start)
	select {
	case <-locked:
	case <-time.After(3 * time.Second):
		t.Fatal("no creation lookup encountered the exclusive SQLite lock")
	}
	select {
	case premature := <-results:
		t.Fatalf("request returned while lock was held: %d %s", premature.Code, premature.Body.String())
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	statuses := make(map[int]int)
	for i := 0; i < 2; i++ {
		select {
		case rec := <-results:
			statuses[rec.Code]++
			if rec.Code == http.StatusConflict && !strings.Contains(rec.Body.String(), "different subscription settings") {
				t.Errorf("unexpected conflict: %s", rec.Body.String())
			}
			if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
				t.Errorf("unexpected response: %d %s", rec.Code, rec.Body.String())
			}
		case <-time.After(8 * time.Second):
			t.Fatal("timed out waiting for creation response")
		}
	}
	if statuses[http.StatusOK] != 1 || statuses[http.StatusConflict] != 1 {
		t.Fatalf("expected one creation and one conflict, got %v", statuses)
	}
	assertQuotaRows(t, db, 1, 0)
}

func TestSubscriptionCancellationRacesCreation(t *testing.T) {
	db, _ := quotaTestDB(t)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	// Both operations start together; one connection makes their write
	// transactions contend without a driver-dependent busy timeout.
	sqlDB.SetMaxOpenConns(1)

	key := strings.Repeat("b", 32)
	const digest = "fixed-request-digest"
	ok, err := reserveSubscriptionCreation(context.Background(), key, digest)
	if err != nil || !ok {
		t.Fatalf("reserve: %v, %v", ok, err)
	}

	create := func() error {
		sub := models.Subcription{Name: "managed", CreationKey: &key, CreationDigest: digest}
		return sub.AddWithQuota(&models.SubscriptionQuota{Provisioning: true, TotalBytes: 100},
			[]models.SubscriptionClientBinding{{UUID: "eb4f5c7e-4a5c-4070-8260-6e38ec52d830"}})
	}
	start := make(chan struct{})
	created := make(chan error, 1)
	cancelled := make(chan *httptest.ResponseRecorder, 1)
	go func() { <-start; created <- create() }()
	go func() {
		<-start
		body, _ := json.Marshal(map[string]string{"key": key})
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/creation-cancel", strings.NewReader(string(body)))
		c.Request.Header.Set("Content-Type", "application/json")
		SubCreationCancel(c)
		cancelled <- rec
	}()
	close(start)
	createErr, response := <-created, <-cancelled
	switch {
	case createErr == nil && response.Code == http.StatusConflict:
		assertQuotaRows(t, db, 1, 1)
	case errors.Is(createErr, models.ErrSubscriptionCreationUnavailable) && response.Code == http.StatusOK:
		assertQuotaRows(t, db, 0, 0)
	default:
		t.Fatalf("inconsistent result: create=%v cancel=%d %s", createErr, response.Code, response.Body.String())
	}
	if err := create(); !errors.Is(err, models.ErrSubscriptionCreationUnavailable) {
		t.Fatalf("creation retry could reuse a terminal reservation: %v", err)
	}
}

func assertQuotaRows(t *testing.T, db *gorm.DB, subscriptions, clients int64) {
	t.Helper()
	for _, target := range []struct {
		model any
		count int64
	}{
		{&models.Subcription{}, subscriptions},
		{&models.SubscriptionClientBinding{}, clients},
	} {
		var count int64
		if err := db.Model(target.model).Count(&count).Error; err != nil || count != target.count {
			t.Errorf("%T: expected %d rows, got %d (%v)", target.model, target.count, count, err)
		}
	}
}
