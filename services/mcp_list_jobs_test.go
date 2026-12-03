package services

import (
	"errors"
	"testing"
	"time"

	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
)

type fakeListAuth struct {
	AuthService
	authList  []string
	allowedID uuid.UUID
}

func (f *fakeListAuth) GetAuthorizationList(*models.Authorization) ([]string, error) {
	return f.authList, nil
}

func (f *fakeListAuth) IsAutorised(a *models.Authorization) (bool, error) {
	return a.ResourceName == f.allowedID.String(), nil
}

type fakeListJobs struct {
	JobService
	gotAuthList []string
	gotParams   models.JobWindowParams
	jobs        []models.Job
}

func (f *fakeListJobs) ListRecentJobs(authList []string, params models.JobWindowParams) ([]models.Job, error) {
	f.gotAuthList = authList
	f.gotParams = params
	return f.jobs, nil
}

func newListJobsMcp(auth AuthService, jobs JobService) *McpServiceImpl {
	return &McpServiceImpl{authService: auth, jobService: jobs}
}

func TestListJobsDefaults(t *testing.T) {
	jobs := &fakeListJobs{}
	m := newListJobsMcp(&fakeListAuth{authList: []string{"*"}}, jobs)

	before := time.Now()
	if _, err := m.listJobs(models.AuditMetadata{}, AgentListJobsInput{}); err != nil {
		t.Fatalf("listJobs: %v", err)
	}

	if jobs.gotParams.Limit != mcpListJobsDefaultLimit {
		t.Fatalf("default limit = %d, want %d", jobs.gotParams.Limit, mcpListJobsDefaultLimit)
	}
	want := before.Add(-mcpListJobsDefaultWindow)
	if d := jobs.gotParams.Since.Sub(want); d > time.Minute || d < -time.Minute {
		t.Fatalf("default since = %v, want about %v", jobs.gotParams.Since, want)
	}
	if len(jobs.gotAuthList) != 1 || jobs.gotAuthList[0] != "*" {
		t.Fatalf("auth list not passed through: %v", jobs.gotAuthList)
	}
}

func TestListJobsRejectsBadInput(t *testing.T) {
	m := newListJobsMcp(&fakeListAuth{authList: []string{"*"}}, &fakeListJobs{})

	cases := map[string]AgentListJobsInput{
		"unknown status":    {Status: "pending"},
		"limit too big":     {Limit: mcpListJobsMaxLimit + 1},
		"negative limit":    {Limit: -1},
		"since not RFC3339": {Since: "yesterday"},
		"task id invalid":   {TaskID: "not-a-uuid"},
	}

	for name, in := range cases {
		if _, err := m.listJobs(models.AuditMetadata{}, in); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestListJobsAcceptsWindowAndLimit(t *testing.T) {
	jobs := &fakeListJobs{}
	m := newListJobsMcp(&fakeListAuth{authList: []string{"*"}}, jobs)

	since := "2026-11-20T00:00:00Z"
	if _, err := m.listJobs(models.AuditMetadata{}, AgentListJobsInput{Since: since, Limit: 5, Status: "failed"}); err != nil {
		t.Fatalf("listJobs: %v", err)
	}

	if jobs.gotParams.Since.UTC().Format(time.RFC3339) != since {
		t.Fatalf("since = %v, want %s", jobs.gotParams.Since, since)
	}
	if jobs.gotParams.Limit != 5 || jobs.gotParams.Status != "failed" {
		t.Fatalf("params = %+v", jobs.gotParams)
	}
}

func TestListJobsTaskFilterNeedsPermission(t *testing.T) {
	allowed := uuid.NewV4()
	denied := uuid.NewV4()
	jobs := &fakeListJobs{}
	m := newListJobsMcp(&fakeListAuth{authList: []string{allowed.String()}, allowedID: allowed}, jobs)

	_, err := m.listJobs(models.AuditMetadata{}, AgentListJobsInput{TaskID: denied.String()})
	if !errors.Is(err, ErrSvcForbidden) {
		t.Fatalf("expected ErrSvcForbidden for an unreadable task, got %v", err)
	}

	if _, err := m.listJobs(models.AuditMetadata{}, AgentListJobsInput{TaskID: allowed.String()}); err != nil {
		t.Fatalf("listJobs for readable task: %v", err)
	}
	if jobs.gotParams.TaskID != allowed {
		t.Fatalf("task filter = %s, want %s", jobs.gotParams.TaskID, allowed)
	}
}

func TestListJobsSummaryOmitsOutput(t *testing.T) {
	job := models.Job{
		ID:       uuid.NewV4(),
		Name:     "run-1",
		Status:   "completed",
		Trigger:  models.TriggerScheduler,
		Owner:    "scheduler-owner",
		Stdout:   "secret output",
		JsonData: map[string]interface{}{"result": "ok"},
	}
	jobs := &fakeListJobs{jobs: []models.Job{job}}
	m := newListJobsMcp(&fakeListAuth{authList: []string{"*"}}, jobs)

	out, err := m.listJobs(models.AuditMetadata{}, AgentListJobsInput{})
	if err != nil {
		t.Fatalf("listJobs: %v", err)
	}
	if len(out) != 1 || out[0].Trigger != models.TriggerScheduler || out[0].Owner != "scheduler-owner" {
		t.Fatalf("unexpected summary: %+v", out)
	}
}
