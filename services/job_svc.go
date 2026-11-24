package services

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/helpers"
	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
	"gorm.io/gorm"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	k8sErrors "k8s.io/apimachinery/pkg/api/errors"
)

type JobService interface {
	ListJobs([]string, models.JobQueryParams) ([]models.Job, int, error)
	ListRecentJobs([]string, models.JobWindowParams) ([]models.Job, error)
	GetJob(uuid.UUID) (models.Job, error)
	GetJobStatus(uuid.UUID) (models.Job, error)
	GetLog(uuid.UUID) (string, error)
	StoreJob(models.Job) (models.Job, error)
	RefreshJob(uuid.UUID) error
	StartWorkers()
}

type JobServiceImpl struct {
	db        *gorm.DB
	config    config.Config
	queue     chan uuid.UUID
	replicaID string
	startOnce sync.Once
}

func NewJobService(database *gorm.DB, config config.Config) JobService {
	return &JobServiceImpl{
		db:        database,
		config:    config,
		queue:     make(chan uuid.UUID, 64),
		replicaID: newReplicaID(),
	}
}

// newReplicaID identifies this API process in job claims. The hostname is the
// pod name in Kubernetes; the suffix keeps restarted processes distinct.
func newReplicaID() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "kriten"
	}
	return host + "-" + uuid.NewV4().String()[:8]
}

func findDelimitedString(str string) ([]byte, error) {
	delimiter := "^JSON"
	index := strings.Index(str, delimiter)

	if index == -1 {
		return nil, nil
	}

	start := index + len(delimiter)
	end := strings.Index(str[start:], delimiter)

	if end == -1 {
		return nil, nil
	}

	return []byte(str[start : start+end]), nil
}

func (j *JobServiceImpl) ListJobs(authList []string, params models.JobQueryParams) ([]models.Job, int, error) {
	var jobs []models.Job

	if len(authList) == 0 {
		return jobs, 0, nil
	}

	authorizeAll, taskIDs := authorisedTaskIDs(authList)
	if !authorizeAll && len(taskIDs) == 0 {
		return jobs, 0, nil
	}

	query := j.db.Model(&models.Job{})
	if !authorizeAll {
		query = query.Where("task_id IN ?", taskIDs)
	}

	if params.Owner != "" {
		query = query.Where("owner ILIKE ?", "%"+params.Owner+"%")
	}
	if params.Name != "" {
		name := "%" + params.Name + "%"
		query = query.Where("(name ILIKE ? OR task_name ILIKE ?)", name, name)
	}
	if params.Status != "" {
		query = query.Where("status = ?", params.Status)
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to count jobs: %w", err)
	}

	ordered := query.Select("id", "name", "task_id", "task_name", "owner", "trigger", "start_time", "completion_time", "failed", "completed", "status", "fail_reason", "created_at", "updated_at").Order("created_at DESC")
	if params.Limit > 0 {
		ordered = ordered.Limit(params.Limit).Offset(params.Offset)
	}

	if err := ordered.Find(&jobs).Error; err != nil {
		return nil, 0, fmt.Errorf("failed to fetch jobs: %w", err)
	}

	return jobs, int(total), nil
}

// authorisedTaskIDs splits an authorisation list into "all tasks" or the
// specific task IDs it names.
func authorisedTaskIDs(authList []string) (bool, []uuid.UUID) {
	var taskIDs []uuid.UUID
	for _, resourceName := range authList {
		if resourceName == "*" {
			return true, nil
		}
		taskID, err := uuid.FromString(resourceName)
		if err != nil {
			continue
		}
		taskIDs = append(taskIDs, taskID)
	}
	return false, taskIDs
}

// listSummaryColumns leaves out stdout and json_data, which are only read per
// job through GetJob.
var listSummaryColumns = []string{
	"id", "name", "task_id", "task_name", "owner", "trigger", "start_time",
	"completion_time", "failed", "completed", "status", "fail_reason",
	"created_at", "updated_at",
}

// ListRecentJobs returns job summaries for tasks in authList, newest first,
// within the time window and limit given by params.
func (j *JobServiceImpl) ListRecentJobs(authList []string, params models.JobWindowParams) ([]models.Job, error) {
	authorizeAll, taskIDs := authorisedTaskIDs(authList)
	if !authorizeAll && len(taskIDs) == 0 {
		return []models.Job{}, nil
	}

	query := j.db.Model(&models.Job{}).Where("created_at >= ?", params.Since)
	if !authorizeAll {
		query = query.Where("task_id IN ?", taskIDs)
	}
	if params.TaskID != uuid.Nil {
		query = query.Where("task_id = ?", params.TaskID)
	}
	if params.Status != "" {
		query = query.Where("status = ?", params.Status)
	}

	var jobs []models.Job
	err := query.Select(listSummaryColumns).Order("created_at DESC").Limit(params.Limit).Find(&jobs).Error
	if err != nil {
		return nil, fmt.Errorf("failed to fetch jobs: %w", err)
	}

	return jobs, nil
}

func (j *JobServiceImpl) GetJob(id uuid.UUID) (models.Job, error) {
	var job models.Job

	res := j.db.Where("id = ?", id).First(&job)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return job, fmt.Errorf("job '%s': %w", id, ErrSvcObjNotFound)
		}
		return job, fmt.Errorf("failed to get job '%s': %w", id, res.Error)
	}

	return job, nil
}

// GetJobStatus returns a job without its stdout and json_data, for frequent
// polling.
func (j *JobServiceImpl) GetJobStatus(id uuid.UUID) (models.Job, error) {
	var job models.Job

	res := j.db.Select("id", "name", "task_id", "status", "failed", "completed", "fail_reason", "completion_time").
		Where("id = ?", id).First(&job)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return job, fmt.Errorf("job '%s': %w", id, ErrSvcObjNotFound)
		}
		return job, fmt.Errorf("failed to get job '%s': %w", id, res.Error)
	}

	return job, nil
}

func (j *JobServiceImpl) GetLog(id uuid.UUID) (string, error) {
	var job models.Job

	res := j.db.Select("id", "stdout").Where("id = ?", id).First(&job)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrRecordNotFound) {
			return "", fmt.Errorf("job '%s': %w", id, ErrSvcObjNotFound)
		}
		return "", fmt.Errorf("failed to get job '%s': %w", id, res.Error)
	}

	return job.Stdout, nil
}

func (j *JobServiceImpl) StoreJob(job models.Job) (models.Job, error) {
	if job.Status == "" {
		job.Status = "running"
	}

	res := j.db.Create(&job)
	if res.Error != nil {
		if errors.Is(res.Error, gorm.ErrDuplicatedKey) {
			return job, fmt.Errorf("job '%s': %w", job.Name, ErrSvcDBDuplicatedKey)
		}
		return job, fmt.Errorf("failed to store job '%s': %w", job.Name, res.Error)
	}

	return job, nil
}

func (j *JobServiceImpl) RefreshJob(id uuid.UUID) error {
	return j.refreshJob(id)
}

func (j *JobServiceImpl) StartWorkers() {
	j.startOnce.Do(func() {
		workerCount := j.config.Jobs.WorkerCount
		if workerCount < 1 {
			workerCount = config.JobsWorkerCountDefault
		}

		pollInterval := time.Duration(j.config.Jobs.PollInterval) * time.Second
		if pollInterval <= 0 {
			pollInterval = time.Duration(config.JobsPollIntervalDefault) * time.Second
		}

		for i := 0; i < workerCount; i++ {
			go j.worker()
		}

		go func() {
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()

			j.enqueueRunningJobs()
			for range ticker.C {
				j.enqueueRunningJobs()
			}
		}()

		log.Printf("job worker pool started with %d workers, polling every %s", workerCount, pollInterval)
	})
}

// enqueueRunningJobs claims a batch of running jobs for this replica and hands
// them to the local worker queue. Claims are rows in Postgres, so replicas
// never refresh the same job at the same time.
func (j *JobServiceImpl) enqueueRunningJobs() {
	ids, err := j.claimRunningJobs(cap(j.queue))
	if err != nil {
		log.Printf("failed to claim running jobs: %v", err)
		return
	}

	for _, id := range ids {
		select {
		case j.queue <- id:
		default:
			j.releaseClaim(id)
		}
	}
}

// claimRunningJobs marks up to limit running jobs as claimed by this replica.
// A job is claimable when it has no claim or its lease has expired, so a
// crashed replica's jobs are picked up once the lease runs out.
func (j *JobServiceImpl) claimRunningJobs(limit int) ([]uuid.UUID, error) {
	var rawIDs []string

	err := j.db.Raw(`
		UPDATE jobs SET claimed_by = ?, claimed_until = NOW() + make_interval(secs => ?)
		WHERE id IN (
			SELECT id FROM jobs
			WHERE status = ? AND (claimed_until IS NULL OR claimed_until < NOW())
			ORDER BY updated_at ASC
			LIMIT ?
			FOR UPDATE SKIP LOCKED
		)
		RETURNING id`,
		j.replicaID, j.config.Jobs.ClaimLease, "running", limit,
	).Scan(&rawIDs).Error
	if err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := uuid.FromString(raw)
		if err != nil {
			continue
		}
		ids = append(ids, id)
	}

	return ids, nil
}

func (j *JobServiceImpl) worker() {
	for id := range j.queue {
		if err := j.refreshJob(id); err != nil {
			log.Printf("failed to refresh job '%s': %v", id, err)
		}
		j.releaseClaim(id)
	}
}

// releaseClaim clears this replica's claim so the job is polled again on the
// next interval. The replica check protects a claim taken over after a lease
// expired.
func (j *JobServiceImpl) releaseClaim(id uuid.UUID) {
	err := j.db.Model(&models.Job{}).
		Where("id = ? AND claimed_by = ?", id, j.replicaID).
		Updates(map[string]interface{}{"claimed_by": "", "claimed_until": nil}).Error
	if err != nil {
		log.Printf("failed to release claim on job '%s': %v", id, err)
	}
}

func (j *JobServiceImpl) refreshJob(id uuid.UUID) error {
	var job models.Job

	if err := j.db.Where("id = ?", id).First(&job).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("job '%s': %w", id, ErrSvcObjNotFound)
		}
		return fmt.Errorf("failed to get job '%s': %w", id, err)
	}

	if job.Status != "running" {
		return nil
	}

	latest, err := j.getJobFromK8s(job.Name)
	if err != nil {
		if k8sErrors.IsNotFound(err) {
			return j.db.Model(&models.Job{}).Where("id = ?", job.ID).Updates(map[string]interface{}{
				"status":      "failed",
				"fail_reason": "job not found in cluster",
			}).Error
		}
		return fmt.Errorf("failed to refresh job '%s': %w", job.Name, err)
	}

	updates := map[string]interface{}{
		"failed":    latest.Failed,
		"completed": latest.Completed,
		"status":    latest.Status,
	}
	if latest.StartTime != "" {
		updates["start_time"] = latest.StartTime
	}
	if latest.CompletionTime != "" {
		updates["completion_time"] = latest.CompletionTime
	}
	if latest.FailReason != "" {
		updates["fail_reason"] = latest.FailReason
	}
	if latest.Stdout != "" {
		updates["stdout"] = latest.Stdout
	}
	if latest.JsonData != nil {
		if b, err := json.Marshal(latest.JsonData); err == nil {
			updates["json_data"] = string(b)
		} else {
			updates["json_data"] = latest.JsonData
		}
	}

	if err := j.db.Model(&models.Job{}).Where("id = ?", job.ID).Updates(updates).Error; err != nil {
		return fmt.Errorf("failed to update job '%s': %w", job.Name, err)
	}

	return nil
}

func (j *JobServiceImpl) getJobFromK8s(jobName string) (models.Job, error) {
	var jobStatus models.Job

	job, err := helpers.GetJob(j.config.Kube, jobName)
	if err != nil {
		return jobStatus, err
	}

	jobStatus.Name = job.Name
	jobStatus.Owner = job.Labels["owner"]
	if !job.Status.StartTime.IsZero() {
		jobStatus.StartTime = job.Status.StartTime.Format(time.UnixDate)
	}
	if job.Status.CompletionTime != nil && !job.Status.CompletionTime.IsZero() {
		jobStatus.CompletionTime = job.Status.CompletionTime.Format(time.UnixDate)
	}
	jobStatus.Failed = job.Status.Failed
	jobStatus.Completed = job.Status.Succeeded
	jobStatus.Status = jobStatusFromK8s(job)

	labelSelector := fmt.Sprintf("job-name=%s", jobName)

	pods, err := helpers.ListPods(j.config.Kube, labelSelector)
	if err != nil {
		return jobStatus, fmt.Errorf("failed to get job '%s' status: %w", jobName, err)
	}

	if len(pods.Items) == 0 {
		return jobStatus, nil
	}

	for i := range pods.Items {
		reason, imagePullFailed := podFailure(&pods.Items[i])
		if imagePullFailed {
			// The container never started, so there are no logs to read.
			jobStatus.FailReason = reason
			return jobStatus, nil
		}
		if reason != "" {
			jobStatus.FailReason = reason
		}
	}

	jobLog, err := j.getK8sLog(jobName)
	if err != nil {
		jobStatus.Stdout = fmt.Sprintf("failed to read logs from containers: %v", err)
	} else {
		jobStatus.Stdout = jobLog
	}

	if jobStatus.Stdout != "" && jobStatus.Status != "running" {
		jobStatus.JsonData = parseJobJSON(jobStatus.Stdout)
	}

	jobStatus.Stdout = truncateStdoutTail(jobStatus.Stdout)

	return jobStatus, nil
}

// podFailure returns the reason a pod's init or application container failed.
// It returns an empty reason when no container failed. imagePullFailed reports
// that a container could not start because its image could not be pulled.
func podFailure(pod *corev1.Pod) (reason string, imagePullFailed bool) {
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.Ready {
			continue
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "ImagePullBackOff" {
			return "failed to pull init container image from container registry.", true
		}
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			if t.Reason == "Error" {
				reason = "failed to clone repo: wrong repo url or incorrect credentials."
			} else {
				reason = fmt.Sprintf("init container failed with exit code %d (reason: %s)", t.ExitCode, t.Reason)
			}
		}
	}

	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Ready {
			continue
		}
		if cs.State.Waiting != nil && cs.State.Waiting.Reason == "ImagePullBackOff" {
			return "failed to pull application container image from container registry.", true
		}
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			reason = fmt.Sprintf("application container failed with exit code %d (reason: %s)", t.ExitCode, t.Reason)
		}
	}

	return reason, false
}

// jobStdoutMaxBytes caps the stdout stored for a job. The end of the output is
// kept, because tracebacks and final errors are printed last.
const jobStdoutMaxBytes = 1 << 20

func truncateStdoutTail(stdout string) string {
	if len(stdout) <= jobStdoutMaxBytes {
		return stdout
	}

	start := len(stdout) - jobStdoutMaxBytes
	for start < len(stdout) && !utf8.RuneStart(stdout[start]) {
		start++
	}

	return fmt.Sprintf("[output truncated: showing last %d bytes]\n", len(stdout)-start) + stdout[start:]
}

func (j *JobServiceImpl) getK8sLog(jobName string) (string, error) {
	var logs string

	labelSelector := "job-name=" + jobName

	pods, err := helpers.ListPods(j.config.Kube, labelSelector)
	if err != nil {
		return logs, err
	}

	if len(pods.Items) == 0 {
		return logs, fmt.Errorf("job '%s' - no running containers", jobName)
	}

	for _, pod := range pods.Items {
		for c := range pod.Spec.InitContainers {
			jobLog, err := helpers.GetLogs(j.config.Kube, pod.Name, pod.Spec.InitContainers[c].Name)
			if err != nil {
				logs += fmt.Sprintf("error reading logs from init container: %v", err)
			} else if jobLog != "" {
				logs += "\n\n## init container logs\n"
				logs += jobLog
			}
		}
		for c := range pod.Spec.Containers {
			jobLog, err := helpers.GetLogs(j.config.Kube, pod.Name, pod.Spec.Containers[c].Name)
			if err != nil {
				logs += fmt.Sprintf("error reading logs from application container: %v", err)
			} else if jobLog != "" {
				logs += "\n\n##application container logs \n"
				logs += jobLog
			}
		}
	}

	return logs, nil
}

// jobStatusFromK8s reports a job as failed only when Kubernetes gives up on it,
// after backoffLimit retries. A single failed pod that is being retried is
// still running.
func jobStatusFromK8s(job *batchv1.Job) string {
	if job.Status.Succeeded != 0 {
		return "completed"
	}
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return "failed"
		}
	}
	return "running"
}

func parseJobJSON(stdout string) map[string]interface{} {
	jsonByte, _ := findDelimitedString(stdout)
	if jsonByte == nil {
		return nil
	}

	replacer := strings.NewReplacer("\n", "", "\\", "")
	jsonString := replacer.Replace(string(jsonByte))

	var data map[string]interface{}
	if err := json.Unmarshal([]byte(jsonString), &data); err != nil {
		return map[string]interface{}{"error": "failed to parse JSON"}
	}

	return data
}
