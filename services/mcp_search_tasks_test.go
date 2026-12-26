package services

import (
	"slices"
	"strings"
	"testing"

	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
)

type fakeSearchTasks struct {
	TaskService
	tasks []*models.Task
}

func (f *fakeSearchTasks) ListTasks(authList []string, _ models.TaskQueryParams) ([]*models.Task, int, error) {
	var out []*models.Task
	for _, task := range f.tasks {
		if slices.Contains(authList, "*") || slices.Contains(authList, task.ID.String()) {
			out = append(out, task)
		}
	}
	return out, len(out), nil
}

func searchTask(name, description string, withSchema bool) *models.Task {
	task := &models.Task{ID: uuid.NewV4(), Name: name, Description: description}
	if withSchema {
		task.Schema = map[string]any{"type": "object"}
	}
	return task
}

func newSearchTasksMcp(auth AuthService, tasks ...*models.Task) *McpServiceImpl {
	return &McpServiceImpl{authService: auth, taskService: &fakeSearchTasks{tasks: tasks}}
}

func names(matches []AgentTaskMatch) []string {
	out := make([]string, 0, len(matches))
	for _, match := range matches {
		out = append(out, match.Name)
	}
	return out
}

func TestSearchTasksRanksNameAboveDescription(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}},
		searchTask("backup", "copies data to disk", true),
		searchTask("disk-cleanup", "removes old files", true),
	)

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if want := []string{"disk-cleanup", "backup"}; !slices.Equal(names(got), want) {
		t.Fatalf("order = %v, want %v", names(got), want)
	}
}

func TestSearchTasksAnyWordMatchesRankedByCount(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}},
		searchTask("disk-check", "checks free space", true),
		searchTask("disk-backup", "backs up volumes", true),
		searchTask("unrelated", "nothing here", true),
	)

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk backup"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 2 || got[0].Name != "disk-backup" {
		t.Fatalf("got %v, want disk-backup first and unrelated excluded", names(got))
	}
}

func TestSearchTasksMatchesTaskByName(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}}, searchTask("restart-nginx", "restarts the web server", true))

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "nginx"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 1 || got[0].Name != "restart-nginx" {
		t.Fatalf("got %v, want restart-nginx", names(got))
	}
}

func TestSearchTasksIncludesSchemalessTaskWithDescription(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}}, searchTask("disk-check", "checks free space", false))

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 1 || got[0].Name != "disk-check" {
		t.Fatalf("got %v, want schemaless task with a description", names(got))
	}
}

func TestSearchTasksIgnoresTasksWithoutDescription(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}},
		searchTask("disk-check", "", true),
		searchTask("disk-cleanup", "", false),
		searchTask("disk-backup", "   ", true),
	)

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %v, want no results for tasks without a description", names(got))
	}
}

func TestSearchTasksRespectsPermissions(t *testing.T) {
	allowed := searchTask("disk-check", "checks free space", true)
	hidden := searchTask("disk-cleanup", "removes old files", true)
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{allowed.ID.String()}}, allowed, hidden)

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 1 || got[0].ID != allowed.ID.String() {
		t.Fatalf("got %v, want only the allowed task", names(got))
	}
}

func TestSearchTasksRejectsBlankQuery(t *testing.T) {
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}})

	for _, query := range []string{"", "   "} {
		if _, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: query}); err == nil {
			t.Fatalf("query %q: expected error", query)
		}
	}
}

func TestSearchTasksLimit(t *testing.T) {
	var tasks []*models.Task
	for i := 0; i < 15; i++ {
		tasks = append(tasks, searchTask("disk-"+strings.Repeat("x", i), "disk task", true))
	}
	m := newSearchTasksMcp(&fakeListAuth{authList: []string{"*"}}, tasks...)

	got, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk"})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != mcpSearchTasksDefaultLimit {
		t.Fatalf("default limit returned %d, want %d", len(got), mcpSearchTasksDefaultLimit)
	}

	got, err = m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk", Limit: 3})
	if err != nil {
		t.Fatalf("searchTasks: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("limit 3 returned %d", len(got))
	}

	if _, err := m.searchTasks(models.AuditMetadata{}, AgentSearchTasksInput{Query: "disk", Limit: mcpSearchTasksMaxLimit + 1}); err == nil {
		t.Fatalf("limit above maximum: expected error")
	}
}
