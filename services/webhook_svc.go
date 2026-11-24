package services

import (
	"fmt"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/models"

	"gorm.io/gorm"

	uuid "github.com/satori/go.uuid"
	"golang.org/x/exp/slices"
)

type WebhookService interface {
	ListWebhooks(uuid.UUID) ([]models.Webhook, error)
	ListTaskWebhooks(uuid.UUID) ([]models.Webhook, error)
	ListAllWebhooks([]string) ([]models.Webhook, error)
	GetWebhook(string) (models.Webhook, error)
	CreateWebhook(models.AuditMetadata, models.Webhook) (models.Webhook, error)
	DeleteWebhook(models.AuditMetadata, string) error
	RunWebhook(models.AuditMetadata, string, string) (models.Job, error)
}

type WebhookServiceImpl struct {
	db           *gorm.DB
	config       config.Config
	auditService AuditService
	taskExecutor TaskExecutor
}

func NewWebhookService(database *gorm.DB, config config.Config, als AuditService, te TaskExecutor) WebhookService {
	return &WebhookServiceImpl{
		db:           database,
		config:       config,
		auditService: als,
		taskExecutor: te,
	}
}

func (w *WebhookServiceImpl) ListWebhooks(userid uuid.UUID) ([]models.Webhook, error) {
	var webHooks []models.Webhook

	res := w.db.Select("id", "owner", "secret", "description", "task_id", "created_at", "updated_at").
		Where("owner = ?", userid).
		Find(&webHooks)

	if res.Error != nil {
		return webHooks, fmt.Errorf("failed to get user webhooks: %w", res.Error)
	}

	return webHooks, nil
}

func (w *WebhookServiceImpl) ListTaskWebhooks(taskID uuid.UUID) ([]models.Webhook, error) {
	var webHooks []models.Webhook

	res := w.db.Select("id", "owner", "secret", "description", "task_id", "created_at", "updated_at").
		Where("task_id = ?", taskID).
		Find(&webHooks)

	if res.Error != nil {
		return webHooks, fmt.Errorf("failed to get task webhooks: %w", res.Error)
	}

	return webHooks, nil
}

func (w *WebhookServiceImpl) ListAllWebhooks(authList []string) ([]models.Webhook, error) {
	var webHooks []models.Webhook
	var res *gorm.DB

	if len(authList) == 0 {
		return webHooks, nil
	}

	if slices.Contains(authList, "*") {
		res = w.db.Find(&webHooks)
	} else {
		res = w.db.Find(&webHooks, authList)
	}
	if res.Error != nil {
		return webHooks, fmt.Errorf("failed to get all webhooks: %w", res.Error)
	}

	return webHooks, nil
}

func (w *WebhookServiceImpl) GetWebhook(id string) (models.Webhook, error) {
	var webHook models.Webhook

	res := w.db.Select("id", "owner", "secret", "description", "task_id", "created_at", "updated_at").
		Where("id = ?", id).
		Find(&webHook)

	if res.Error != nil {
		return models.Webhook{}, fmt.Errorf("failed to find webhook '%s': %w", id, res.Error)
	}

	if res.RowsAffected == 0 {
		return models.Webhook{}, fmt.Errorf("webhook '%s': %w", id, ErrSvcObjNotFound)
	}

	return webHook, nil
}

// webhookTarget names a webhook by its description (webhooks have no separate
// name), its id and the name of the task it runs.
func (w *WebhookServiceImpl) webhookTarget(hook models.Webhook) string {
	var names []string
	w.db.Model(&models.Task{}).Where("id = ?", hook.TaskID).Limit(1).Pluck("name", &names)
	taskName := ""
	if len(names) > 0 {
		taskName = names[0]
	}
	return AuditTarget("name", hook.Description, "id", hook.ID.String(), "task", taskName)
}

func (w *WebhookServiceImpl) CreateWebhook(meta models.AuditMetadata, webHook models.Webhook) (models.Webhook, error) {
	audit := w.auditService.InitialiseAuditLog(meta, "create", "webHooks", AuditTarget("name", webHook.Description))
	defer func() { w.auditService.CreateAudit(audit) }()

	webHook.Owner = meta.UserID

	res := w.db.Create(&webHook)
	if res.Error != nil {
		return models.Webhook{}, fmt.Errorf("failed to create webhook: %w", res.Error)
	}

	audit.EventTarget = w.webhookTarget(webHook)
	audit.Status = "success"
	return webHook, nil
}

func (w *WebhookServiceImpl) DeleteWebhook(meta models.AuditMetadata, id string) error {
	audit := w.auditService.InitialiseAuditLog(meta, "delete", "webHooks", AuditTarget("id", id))
	defer func() { w.auditService.CreateAudit(audit) }()

	webHook, err := w.GetWebhook(id)
	if err != nil {
		return fmt.Errorf("failed to get webhook '%s': %w", id, err)
	}
	audit.EventTarget = w.webhookTarget(webHook)

	res := w.db.Unscoped().Delete(&webHook)
	if res.Error != nil {
		return fmt.Errorf("failed to delete webhook '%s': %w", id, res.Error)
	}

	audit.Status = "success"
	return nil
}

func (w *WebhookServiceImpl) RunWebhook(meta models.AuditMetadata, id string, extraVars string) (models.Job, error) {
	audit := w.auditService.InitialiseAuditLog(meta, "run", "webHooks", AuditTarget("id", id))
	defer func() { w.auditService.CreateAudit(audit) }()

	webHook, err := w.GetWebhook(id)
	if err != nil {
		return models.Job{}, fmt.Errorf("failed to get webhook '%s': %w", id, err)
	}

	audit.EventTarget = w.webhookTarget(webHook)

	job, err := w.taskExecutor.ExecuteTask(models.TriggerWebhook, meta.UserName, webHook.TaskID, extraVars)
	if err != nil {
		return models.Job{}, err
	}

	audit.Status = "success"
	return job, nil
}
