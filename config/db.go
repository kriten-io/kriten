package config

import (
	"log"

	"github.com/kriten-io/kriten/models"
	"github.com/lib/pq"

	"golang.org/x/crypto/bcrypt"

	"gorm.io/gorm"
)

// redactLegacyTokenAudits replaces plaintext API token keys that older builds
// wrote into the audit log as the event target. Only values in the key format
// are changed, so the step is safe to run on every startup.
func redactLegacyTokenAudits(db *gorm.DB) {
	if err := db.Exec(
		"UPDATE audit_logs SET event_target = 'redacted' WHERE event_category = 'apiTokens' AND event_target ~ '^kri_[A-Za-z0-9]{36}$'",
	).Error; err != nil {
		log.Println("Error redacting legacy API token audit entries")
		log.Println(err)
	}
}

// schemaMigrationLockKey is the Postgres advisory lock taken while migrating, so
// replicas starting together migrate one at a time.
const schemaMigrationLockKey = 7273610001

func InitDB(db *gorm.DB, rp string) {
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("SELECT pg_advisory_xact_lock(?)", schemaMigrationLockKey).Error; err != nil {
			return err
		}

		return tx.AutoMigrate(
			&models.AuditLog{},
			&models.Group{},
			&models.Role{},
			&models.User{},
			&models.ApiToken{},
			&models.Webhook{},
			&models.Runner{},
			&models.RunnerSecret{},
			&models.Task{},
			&models.Job{},
			&models.Scheduler{},
		)
	})
	if err != nil {
		log.Println("Error during Postgres AutoMigrate")
		log.Println(err)
	}

	redactLegacyTokenAudits(db)

	bytes, err := bcrypt.GenerateFromPassword([]byte(rp), bcrypt.DefaultCost)
	if err != nil {
		return
	}
	root_passwd_hashed := string(bytes)

	var root = models.User{Username: "root", Password: root_passwd_hashed, Provider: "local", Builtin: true}
	db.FirstOrCreate(&root)

	if err := db.Where(&root).
		Assign(&root).
		FirstOrCreate(&models.User{}).Error; err != nil {
		return
	}

	var adminRole = models.Role{
		Name: "Admin", Resource: "*",
		Resource_IDs: pq.StringArray{"*"},
		Access:       "write",
		Builtin:      true,
	}
	db.FirstOrCreate(&adminRole)

	var adminGroup = models.Group{
		Name:     "Admin",
		Provider: "local",
		User_IDs: pq.StringArray{root.ID.String()},
		Role_IDs: pq.StringArray{adminRole.ID.String()},
		Builtin:  true,
	}
	db.FirstOrCreate(&adminGroup)

	db.Updates(&root)

	var builtinRoles = []models.Role{
		{Name: "WriteAllRunners", Resource: "runners", Resource_IDs: pq.StringArray{"*"}, Access: "write", Builtin: true},
		{Name: "WriteAllTasks", Resource: "tasks", Resource_IDs: pq.StringArray{"*"}, Access: "write", Builtin: true},
		{Name: "ExecuteAllTasks", Resource: "tasks", Resource_IDs: pq.StringArray{"*"}, Access: "execute", Builtin: true},
		{Name: "WriteAllUsers", Resource: "users", Resource_IDs: pq.StringArray{"*"}, Access: "write", Builtin: true},
		{Name: "WriteAllRoles", Resource: "roles", Resource_IDs: pq.StringArray{"*"}, Access: "write", Builtin: true},
	}
	db.Create(&builtinRoles)

	// Created separately: the batch above fails on existing databases because
	// role names are unique, which would stop newer builtin roles being added.
	var writeAllSchedulers = models.Role{
		Name: "WriteAllSchedulers", Resource: "schedulers",
		Resource_IDs: pq.StringArray{"*"},
		Access:       "write",
		Builtin:      true,
	}
	db.Where(models.Role{Name: writeAllSchedulers.Name}).FirstOrCreate(&writeAllSchedulers)

	// Attach to the builtin Admin group. Idempotent, and also covers databases
	// where the Admin group was created before this role existed.
	if err := db.Exec(
		"UPDATE groups SET roles = array_append(roles, ?) WHERE name = 'Admin' AND builtin AND NOT (? = ANY(roles))",
		writeAllSchedulers.ID.String(), writeAllSchedulers.ID.String(),
	).Error; err != nil {
		log.Println("Error attaching WriteAllSchedulers to Admin group")
		log.Println(err)
	}

	// rules to preveng builtin deletion or update
	db.Exec("CREATE RULE builtin_del_users AS ON DELETE TO users WHERE builtin DO INSTEAD nothing;")
	db.Exec("CREATE RULE builtin_del_groups AS ON DELETE TO groups WHERE builtin DO INSTEAD nothing;")
	db.Exec("CREATE RULE builtin_del_roles AS ON DELETE TO roles WHERE builtin DO INSTEAD nothing;")
	db.Exec("CREATE RULE builtin_upd_roles AS ON UPDATE TO roles WHERE old.builtin DO INSTEAD nothing;")
}
