package services

import (
	"fmt"
	"testing"
	"time"

	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
	"gorm.io/gorm"
)

func seedRun(t *testing.T, db *gorm.DB, taskID uuid.UUID, status string, trigger string, createdAt time.Time) {
	t.Helper()

	job := models.Job{
		Name:      fmt.Sprintf("list-%s-%s", status, uuid.NewV4().String()[:8]),
		TaskID:    taskID,
		TaskName:  "list-test",
		Owner:     "owner",
		Status:    status,
		Trigger:   trigger,
		Stdout:    "stored output",
		JsonData:  map[string]interface{}{"n": 1},
		CreatedAt: createdAt,
		UpdatedAt: createdAt,
	}
	if err := db.Create(&job).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
}

func TestListRecentJobsFiltersAndOrders(t *testing.T) {
	db := claimTestDB(t)
	svc := claimTestService(db)

	taskA := uuid.NewV4()
	taskB := uuid.NewV4()
	now := time.Now()

	seedRun(t, db, taskA, "completed", models.TriggerManual, now.Add(-1*time.Hour))
	seedRun(t, db, taskA, "failed", models.TriggerScheduler, now.Add(-2*time.Hour))
	seedRun(t, db, taskA, "completed", models.TriggerScheduler, now.Add(-72*time.Hour))
	seedRun(t, db, taskB, "completed", models.TriggerWebhook, now.Add(-30*time.Minute))

	since := now.Add(-24 * time.Hour)

	t.Run("only tasks in the auth list", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{taskA.String()}, models.JobWindowParams{Since: since, Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(jobs) != 2 {
			t.Fatalf("expected 2 runs of task A inside the window, got %d", len(jobs))
		}
		for _, job := range jobs {
			if job.TaskID != taskA {
				t.Fatalf("run of task %s leaked into task A listing", job.TaskID)
			}
		}
	})

	t.Run("task filter", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{"*"}, models.JobWindowParams{TaskID: taskB, Since: since, Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(jobs) != 1 || jobs[0].TaskID != taskB {
			t.Fatalf("expected the single run of task B, got %d", len(jobs))
		}
	})

	t.Run("window excludes older runs", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{taskA.String()}, models.JobWindowParams{Since: now.Add(-100 * time.Hour), Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(jobs) != 3 {
			t.Fatalf("expected all 3 runs of task A in the wider window, got %d", len(jobs))
		}
	})

	t.Run("status filter", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{"*"}, models.JobWindowParams{Status: "failed", Since: since, Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(jobs) != 1 || jobs[0].Status != "failed" {
			t.Fatalf("expected one failed run, got %d", len(jobs))
		}
	})

	t.Run("limit and newest first", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{"*"}, models.JobWindowParams{Since: since, Limit: 2})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		if len(jobs) != 2 {
			t.Fatalf("expected limit 2, got %d", len(jobs))
		}
		if !jobs[0].CreatedAt.After(jobs[1].CreatedAt) {
			t.Fatal("runs are not ordered newest first")
		}
	})

	t.Run("summaries leave out stdout and json_data", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs([]string{"*"}, models.JobWindowParams{Since: since, Limit: 100})
		if err != nil {
			t.Fatalf("list: %v", err)
		}
		for _, job := range jobs {
			if job.Stdout != "" || job.JsonData != nil {
				t.Fatalf("summary loaded stdout or json_data for run %s", job.ID)
			}
			if job.Trigger == "" {
				t.Fatalf("summary is missing trigger for run %s", job.ID)
			}
		}
	})

	t.Run("empty auth list returns nothing", func(t *testing.T) {
		jobs, err := svc.ListRecentJobs(nil, models.JobWindowParams{Since: since, Limit: 100})
		if err != nil || len(jobs) != 0 {
			t.Fatalf("expected no runs, got %d (err %v)", len(jobs), err)
		}
	})
}
