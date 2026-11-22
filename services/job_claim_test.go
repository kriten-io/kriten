package services

import (
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// These tests need a Postgres database. Set KRITEN_TEST_DSN to a DSN for a
// database that can be emptied, for example:
//
//	host=localhost port=55432 user=postgres password=pg dbname=kriten_test sslmode=disable
func claimTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	dsn := os.Getenv("KRITEN_TEST_DSN")
	if dsn == "" {
		t.Skip("KRITEN_TEST_DSN not set")
	}

	db, err := gorm.Open(postgres.New(postgres.Config{
		DSN:                  dsn,
		PreferSimpleProtocol: true,
	}), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := db.AutoMigrate(&models.Job{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := db.Exec("DELETE FROM jobs").Error; err != nil {
		t.Fatalf("clean jobs: %v", err)
	}
	return db
}

func claimTestService(db *gorm.DB) *JobServiceImpl {
	cfg := config.Config{}
	cfg.Jobs.ClaimLease = 30

	return &JobServiceImpl{
		db:        db,
		config:    cfg,
		queue:     make(chan uuid.UUID, 64),
		replicaID: "replica-" + uuid.NewV4().String()[:8],
	}
}

func seedJobs(t *testing.T, db *gorm.DB, status string, n int) []uuid.UUID {
	t.Helper()

	ids := make([]uuid.UUID, 0, n)
	for i := 0; i < n; i++ {
		job := models.Job{
			Name:     fmt.Sprintf("claim-%s-%d-%s", status, i, uuid.NewV4().String()[:8]),
			TaskName: "claim-test",
			Status:   status,
		}
		if err := db.Create(&job).Error; err != nil {
			t.Fatalf("seed job: %v", err)
		}
		ids = append(ids, job.ID)
	}
	return ids
}

func TestClaimRunningJobsNoOverlapBetweenReplicas(t *testing.T) {
	db := claimTestDB(t)
	seedJobs(t, db, "running", 20)

	replicaA := claimTestService(db)
	replicaB := claimTestService(db)

	var wg sync.WaitGroup
	results := make([][]uuid.UUID, 2)
	errs := make([]error, 2)
	for i, svc := range []*JobServiceImpl{replicaA, replicaB} {
		wg.Add(1)
		go func(i int, svc *JobServiceImpl) {
			defer wg.Done()
			results[i], errs[i] = svc.claimRunningJobs(20)
		}(i, svc)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
	}

	seen := map[uuid.UUID]int{}
	for _, batch := range results {
		for _, id := range batch {
			seen[id]++
		}
	}
	for id, count := range seen {
		if count > 1 {
			t.Fatalf("job %s claimed by more than one replica", id)
		}
	}
	if len(seen) != 20 {
		t.Fatalf("expected all 20 running jobs claimed once, got %d", len(seen))
	}
}

func TestClaimSkipsTerminalAndActiveClaims(t *testing.T) {
	db := claimTestDB(t)
	seedJobs(t, db, "completed", 3)
	seedJobs(t, db, "running", 2)

	replicaA := claimTestService(db)
	replicaB := claimTestService(db)

	first, err := replicaA.claimRunningJobs(10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(first) != 2 {
		t.Fatalf("expected 2 running jobs, got %d", len(first))
	}

	second, err := replicaB.claimRunningJobs(10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no claimable jobs while leases are active, got %d", len(second))
	}
}

func TestClaimLeaseExpiryAllowsTakeover(t *testing.T) {
	db := claimTestDB(t)
	seedJobs(t, db, "running", 3)

	replicaA := claimTestService(db)
	replicaB := claimTestService(db)

	if _, err := replicaA.claimRunningJobs(10); err != nil {
		t.Fatalf("claim: %v", err)
	}

	// Simulate replicaA crashing: its leases run out.
	if err := db.Exec("UPDATE jobs SET claimed_until = NOW() - INTERVAL '1 second'").Error; err != nil {
		t.Fatalf("expire leases: %v", err)
	}

	taken, err := replicaB.claimRunningJobs(10)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(taken) != 3 {
		t.Fatalf("expected replicaB to take over 3 expired claims, got %d", len(taken))
	}

	var owners []string
	if err := db.Model(&models.Job{}).Where("status = ?", "running").Pluck("claimed_by", &owners).Error; err != nil {
		t.Fatalf("read owners: %v", err)
	}
	for _, owner := range owners {
		if owner != replicaB.replicaID {
			t.Fatalf("expected claims owned by %s, got %s", replicaB.replicaID, owner)
		}
	}
}

func TestReleaseClaimOnlyByOwner(t *testing.T) {
	db := claimTestDB(t)
	seedJobs(t, db, "running", 1)

	replicaA := claimTestService(db)
	replicaB := claimTestService(db)

	claimed, err := replicaA.claimRunningJobs(1)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: ids=%d err=%v", len(claimed), err)
	}
	id := claimed[0]

	replicaB.releaseClaim(id)

	var job models.Job
	if err := db.Where("id = ?", id).First(&job).Error; err != nil {
		t.Fatalf("read job: %v", err)
	}
	if job.ClaimedBy != replicaA.replicaID {
		t.Fatalf("release by a non-owner must not clear the claim, owner is %q", job.ClaimedBy)
	}

	replicaA.releaseClaim(id)

	var released models.Job
	if err := db.Where("id = ?", id).First(&released).Error; err != nil {
		t.Fatalf("read job: %v", err)
	}
	if released.ClaimedBy != "" || released.ClaimedUntil != nil {
		t.Fatalf("owner release must clear the claim, got by=%q until=%v", released.ClaimedBy, released.ClaimedUntil)
	}

	again, err := replicaB.claimRunningJobs(1)
	if err != nil || len(again) != 1 {
		t.Fatalf("released job should be claimable: ids=%d err=%v", len(again), err)
	}
}
