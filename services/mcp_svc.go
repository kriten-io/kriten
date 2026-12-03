package services

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/models"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	uuid "github.com/satori/go.uuid"
)

type callerContextKey struct{}

// WithCaller stores the authenticated caller on the request context. The MCP
// server is built per request, so tool handlers act as this caller.
func WithCaller(ctx context.Context, meta models.AuditMetadata) context.Context {
	return context.WithValue(ctx, callerContextKey{}, meta)
}

func callerFromContext(ctx context.Context) (models.AuditMetadata, bool) {
	meta, ok := ctx.Value(callerContextKey{}).(models.AuditMetadata)
	return meta, ok
}

type McpService interface {
	Handler() http.Handler
}

type McpServiceImpl struct {
	taskService TaskService
	jobService  JobService
	authService AuthService
	config      config.MCPConfig
	handler     http.Handler
}

// AgentTask is the subset of a Task exposed to MCP agents. Commands, runner
// details and secrets are deliberately left out.
type AgentTask struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Schema      map[string]any `json:"schema"`
}

type AgentTaskList struct {
	Tasks []AgentTask `json:"tasks"`
}

type AgentTaskIDInput struct {
	ID string `json:"id" jsonschema:"the task id"`
}

type AgentRunTaskInput struct {
	ID        string         `json:"id" jsonschema:"the task id"`
	ExtraVars map[string]any `json:"extra_vars,omitempty" jsonschema:"extra vars as a JSON object matching the task schema"`
}

type AgentGetJobInput struct {
	ID          string `json:"id" jsonschema:"the job id returned by run_task"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"seconds to wait for a running job to finish, up to the server's configured maximum (default 0)"`
}

type AgentListJobsInput struct {
	TaskID string `json:"task_id,omitempty" jsonschema:"only list runs of this task id"`
	Status string `json:"status,omitempty" jsonschema:"only list runs with this status: running, completed or failed"`
	Since  string `json:"since,omitempty" jsonschema:"RFC3339 timestamp; only list runs created at or after it (default 24 hours ago)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"maximum runs to return, newest first (default 20, maximum 100)"`
}

// AgentJobSummary omits stdout and json_data. get_job returns those for one job.
type AgentJobSummary struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	TaskID         string `json:"task_id"`
	TaskName       string `json:"task_name"`
	Status         string `json:"status"`
	Trigger        string `json:"trigger,omitempty"`
	Owner          string `json:"owner"`
	StartTime      string `json:"start_time,omitempty"`
	CompletionTime string `json:"completion_time,omitempty"`
	Completed      int32  `json:"completed"`
	Failed         int32  `json:"failed"`
	FailReason     string `json:"failed_reason,omitempty"`
}

type AgentJobList struct {
	Jobs []AgentJobSummary `json:"jobs"`
}

type AgentJobResult struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	TaskName        string         `json:"task_name"`
	Status          string         `json:"status"`
	Completed       int32          `json:"completed"`
	Failed          int32          `json:"failed"`
	FailReason      string         `json:"failed_reason,omitempty"`
	StartTime       string         `json:"start_time,omitempty"`
	CompletionTime  string         `json:"completion_time,omitempty"`
	Stdout          string         `json:"stdout,omitempty"`
	StdoutTruncated bool           `json:"stdout_truncated,omitempty"`
	JsonData        map[string]any `json:"json_data,omitempty"`
}

const mcpServerName = "kriten"

const (
	mcpListJobsDefaultLimit  = 20
	mcpListJobsMaxLimit      = 100
	mcpListJobsDefaultWindow = 24 * time.Hour
)

func NewMcpService(ts TaskService, js JobService, as AuthService, cfg config.MCPConfig) McpService {
	s := &McpServiceImpl{
		taskService: ts,
		jobService:  js,
		authService: as,
		config:      cfg,
	}

	s.handler = mcp.NewStreamableHTTPHandler(
		func(r *http.Request) *mcp.Server { return s.newServer(r.Context()) },
		&mcp.StreamableHTTPOptions{
			Stateless:    true,
			JSONResponse: true,
		},
	)

	return s
}

func (m *McpServiceImpl) Handler() http.Handler {
	return m.handler
}

func (m *McpServiceImpl) newServer(ctx context.Context) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: mcpServerName, Version: "v1.0.0"}, &mcp.ServerOptions{
		Instructions: "Discover tasks with list_tasks and get_task. Each task's schema describes the extra vars to pass to run_task. Only tasks with a schema are available. run_task returns a job id; call get_job with that id to read the result. Use list_jobs to find earlier and scheduled runs of a task, then get_job for the output of a run.",
	})

	caller, authenticated := callerFromContext(ctx)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_tasks",
		Description: "List tasks available to you that have a schema, including their descriptions and input schemas.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, AgentTaskList, error) {
		if !authenticated {
			return nil, AgentTaskList{}, ErrSvcForbidden
		}
		tasks, err := m.listTasks(caller)
		if err != nil {
			return nil, AgentTaskList{}, err
		}
		return nil, AgentTaskList{Tasks: tasks}, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_task",
		Description: "Get one task with its description and input schema. Use the schema to build extra_vars for run_task.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in AgentTaskIDInput) (*mcp.CallToolResult, AgentTask, error) {
		if !authenticated {
			return nil, AgentTask{}, ErrSvcForbidden
		}
		task, err := m.getTask(caller, in.ID)
		if err != nil {
			return nil, AgentTask{}, err
		}
		return nil, task, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "run_task",
		Description: "Run a task with extra_vars that must match the task's input schema. Returns the created job id and status. Use get_job with the id to read the result.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in AgentRunTaskInput) (*mcp.CallToolResult, AgentJobResult, error) {
		if !authenticated {
			return nil, AgentJobResult{}, ErrSvcForbidden
		}
		job, err := m.runTask(caller, in.ID, in.ExtraVars)
		if err != nil {
			return nil, AgentJobResult{}, err
		}
		return nil, job, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_job",
		Description: fmt.Sprintf("Get the status and result of a job started by run_task: status, completed and failed counts, failure reason, stdout and json_data. Pass wait_seconds (up to %d) to wait for a running job to finish.", m.config.MaxWaitSeconds),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in AgentGetJobInput) (*mcp.CallToolResult, AgentJobResult, error) {
		if !authenticated {
			return nil, AgentJobResult{}, ErrSvcForbidden
		}
		job, err := m.getJob(ctx, caller, in.ID, in.WaitSeconds)
		if err != nil {
			return nil, AgentJobResult{}, err
		}
		return nil, job, nil
	})

	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_jobs",
		Description: "List recent runs of tasks you can execute, newest first, with status, counts, failure reason, owner and trigger (manual, scheduler or webhook). Filter by task_id, status, and since (RFC3339, default 24 hours ago); limit defaults to 20 and is capped at 100. Summaries only: use get_job for stdout and json_data.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in AgentListJobsInput) (*mcp.CallToolResult, AgentJobList, error) {
		if !authenticated {
			return nil, AgentJobList{}, ErrSvcForbidden
		}
		jobs, err := m.listJobs(caller, in)
		if err != nil {
			return nil, AgentJobList{}, err
		}
		return nil, AgentJobList{Jobs: jobs}, nil
	})

	return server
}

// listJobs returns run summaries for the caller's tasks. Visibility follows the
// same rules as GET /jobs: a run is visible when the caller can execute or read
// its task. Filtering by task_id requires the same permission for that task.
func (m *McpServiceImpl) listJobs(caller models.AuditMetadata, in AgentListJobsInput) ([]AgentJobSummary, error) {
	params := models.JobWindowParams{
		Status: in.Status,
		Since:  time.Now().Add(-mcpListJobsDefaultWindow),
		Limit:  mcpListJobsDefaultLimit,
	}

	switch in.Status {
	case "", "running", "completed", "failed":
	default:
		return nil, fmt.Errorf("status must be running, completed or failed")
	}

	if in.Limit < 0 || in.Limit > mcpListJobsMaxLimit {
		return nil, fmt.Errorf("limit must be between 1 and %d", mcpListJobsMaxLimit)
	}
	if in.Limit > 0 {
		params.Limit = in.Limit
	}

	if in.Since != "" {
		since, err := time.Parse(time.RFC3339, in.Since)
		if err != nil {
			return nil, fmt.Errorf("since must be an RFC3339 timestamp")
		}
		params.Since = since
	}

	if in.TaskID != "" {
		taskID, err := uuid.FromString(in.TaskID)
		if err != nil {
			return nil, fmt.Errorf("invalid task id format")
		}
		if err := m.authorise(caller, taskID, "read"); err != nil {
			return nil, err
		}
		params.TaskID = taskID
	}

	authList, err := m.authService.GetAuthorizationList(&models.Authorization{
		UserID:   caller.UserID,
		Provider: caller.Provider,
		Resource: "jobs",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get job authorisations: %w", err)
	}

	jobs, err := m.jobService.ListRecentJobs(authList, params)
	if err != nil {
		return nil, err
	}

	result := make([]AgentJobSummary, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, toAgentJobSummary(job))
	}
	return result, nil
}

func toAgentJobSummary(job models.Job) AgentJobSummary {
	return AgentJobSummary{
		ID:             job.ID.String(),
		Name:           job.Name,
		TaskID:         job.TaskID.String(),
		TaskName:       job.TaskName,
		Status:         job.Status,
		Trigger:        job.Trigger,
		Owner:          job.Owner,
		StartTime:      job.StartTime,
		CompletionTime: job.CompletionTime,
		Completed:      job.Completed,
		Failed:         job.Failed,
		FailReason:     job.FailReason,
	}
}

// listTasks returns the caller's tasks that have a schema. Visibility follows
// the same RBAC list as GET /tasks.
func (m *McpServiceImpl) listTasks(caller models.AuditMetadata) ([]AgentTask, error) {
	authList, err := m.authService.GetAuthorizationList(&models.Authorization{
		UserID:   caller.UserID,
		Provider: caller.Provider,
		Resource: "tasks",
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get task authorisations: %w", err)
	}

	tasks, _, err := m.taskService.ListTasks(authList, models.TaskQueryParams{})
	if err != nil {
		return nil, err
	}

	result := []AgentTask{}
	for _, task := range tasks {
		if len(task.Schema) == 0 {
			continue
		}
		result = append(result, toAgentTask(task))
	}
	return result, nil
}

func (m *McpServiceImpl) getTask(caller models.AuditMetadata, rawID string) (AgentTask, error) {
	id, err := uuid.FromString(rawID)
	if err != nil {
		return AgentTask{}, fmt.Errorf("invalid task id format")
	}

	if err := m.authorise(caller, id, "read"); err != nil {
		return AgentTask{}, err
	}

	task, err := m.taskService.GetTask(id)
	if err != nil {
		return AgentTask{}, err
	}
	if len(task.Schema) == 0 {
		return AgentTask{}, fmt.Errorf("task '%s': %w", task.Name, ErrSvcTaskNoSchema)
	}

	return toAgentTask(task), nil
}

func (m *McpServiceImpl) runTask(caller models.AuditMetadata, rawID string, extraVars map[string]any) (AgentJobResult, error) {
	id, err := uuid.FromString(rawID)
	if err != nil {
		return AgentJobResult{}, fmt.Errorf("invalid task id format")
	}

	if err := m.authorise(caller, id, "execute"); err != nil {
		return AgentJobResult{}, err
	}

	task, err := m.taskService.GetTask(id)
	if err != nil {
		return AgentJobResult{}, err
	}
	if len(task.Schema) == 0 {
		return AgentJobResult{}, fmt.Errorf("task '%s': %w", task.Name, ErrSvcTaskNoSchema)
	}

	if extraVars == nil {
		extraVars = map[string]any{}
	}
	payload, err := json.Marshal(extraVars)
	if err != nil {
		return AgentJobResult{}, fmt.Errorf("invalid extra vars: %w", err)
	}

	job, err := m.taskService.RunTask(caller, caller.UserName, id, string(payload))
	if err != nil {
		return AgentJobResult{}, err
	}

	return toAgentJobResult(job, m.config.StdoutLimit), nil
}

// getJob returns a job's current state. Running jobs are refreshed from the
// cluster, and when waitSeconds is set the call polls until the job finishes or
// the wait expires. Read access follows GET /jobs/:id: read or execute on the
// job's task.
func (m *McpServiceImpl) getJob(ctx context.Context, caller models.AuditMetadata, rawID string, waitSeconds int) (AgentJobResult, error) {
	if waitSeconds < 0 || waitSeconds > m.config.MaxWaitSeconds {
		return AgentJobResult{}, fmt.Errorf("wait_seconds must be between 0 and %d", m.config.MaxWaitSeconds)
	}

	id, err := uuid.FromString(rawID)
	if err != nil {
		return AgentJobResult{}, fmt.Errorf("invalid job id format")
	}

	job, err := m.jobService.GetJob(id)
	if err != nil {
		return AgentJobResult{}, err
	}

	allowed, err := m.authService.IsAutorised(&models.Authorization{
		UserID:       caller.UserID,
		Provider:     caller.Provider,
		Resource:     "jobs",
		ResourceName: job.TaskID.String(),
		Access:       "read",
	})
	if err != nil {
		return AgentJobResult{}, fmt.Errorf("job '%s' authorisation: %w", id, err)
	}
	if !allowed {
		return AgentJobResult{}, fmt.Errorf("job '%s': %w", id, ErrSvcForbidden)
	}

	deadline := time.Now().Add(time.Duration(waitSeconds) * time.Second)
	for job.Status == "running" {
		if err := m.jobService.RefreshJob(id); err != nil {
			log.Printf("mcp get_job: failed to refresh job '%s': %v", id, err)
		}
		job, err = m.jobService.GetJob(id)
		if err != nil {
			return AgentJobResult{}, err
		}
		if job.Status != "running" || !time.Now().Before(deadline) {
			break
		}

		select {
		case <-ctx.Done():
			return toAgentJobResult(job, m.config.StdoutLimit), nil
		case <-time.After(min(time.Duration(m.config.PollIntervalMs)*time.Millisecond, time.Until(deadline))):
		}
	}

	return toAgentJobResult(job, m.config.StdoutLimit), nil
}

// authorise mirrors the REST route checks for a single task.
func (m *McpServiceImpl) authorise(caller models.AuditMetadata, id uuid.UUID, access string) error {
	allowed, err := m.authService.IsAutorised(&models.Authorization{
		UserID:       caller.UserID,
		Provider:     caller.Provider,
		Resource:     "tasks",
		ResourceName: id.String(),
		Access:       access,
	})
	if err != nil {
		return fmt.Errorf("task '%s' authorisation: %w", id, err)
	}
	if !allowed {
		return fmt.Errorf("task '%s': %w", id, ErrSvcForbidden)
	}
	return nil
}

func toAgentTask(task *models.Task) AgentTask {
	return AgentTask{
		ID:          task.ID.String(),
		Name:        task.Name,
		Description: task.Description,
		Schema:      task.Schema,
	}
}

func toAgentJobResult(job models.Job, stdoutLimit int) AgentJobResult {
	stdout, truncated := capStdout(job.Stdout, stdoutLimit)
	return AgentJobResult{
		ID:              job.ID.String(),
		Name:            job.Name,
		TaskName:        job.TaskName,
		Status:          job.Status,
		Completed:       job.Completed,
		Failed:          job.Failed,
		FailReason:      job.FailReason,
		StartTime:       job.StartTime,
		CompletionTime:  job.CompletionTime,
		Stdout:          stdout,
		StdoutTruncated: truncated,
		JsonData:        job.JsonData,
	}
}

// capStdout trims output to limit bytes without splitting a UTF-8 character.
func capStdout(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
