package grpcserver

import (
	"errors"
	"time"

	"github.com/kriten-io/kriten/models"
	kritenv1 "github.com/kriten-io/kriten/proto/kriten/v1"
	"github.com/kriten-io/kriten/services"

	uuid "github.com/satori/go.uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// toStatus maps service errors to gRPC status codes, following the HTTP error
// handler in middlewares/err_handler.go.
func toStatus(err error) error {
	if err == nil {
		return nil
	}

	switch {
	case errors.Is(err, services.ErrSvcObjNotFound):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, services.ErrSvcForbidden):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, services.ErrSvcObjExists):
		return status.Error(codes.AlreadyExists, err.Error())
	case errors.Is(err, services.ErrSvcObjInUse),
		errors.Is(err, services.ErrSvcUserGroupMembership):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, services.ErrSvcObjNameK8sConfMap),
		errors.Is(err, services.ErrSvcTaskSchemaValidation),
		errors.Is(err, services.ErrSvcTaskNoRunner),
		errors.Is(err, services.ErrSvcTaskNoSchema),
		errors.Is(err, services.ErrSvcDBDuplicatedKey),
		errors.Is(err, services.ErrSvcDeleteBuiltin),
		errors.Is(err, services.ErrSvcAuthProviderMismatch),
		errors.Is(err, services.ErrSvcSchedulerCron),
		errors.Is(err, services.ErrSvcSchedulerValidation),
		errors.Is(err, services.ErrSvcRoleValidation),
		errors.Is(err, services.ErrSvcRoleBindingValidation):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

func taskToProto(task *models.Task) (*kritenv1.Task, error) {
	out := &kritenv1.Task{
		Id:          task.ID.String(),
		Name:        task.Name,
		Description: task.Description,
		RunnerId:    task.RunnerID.String(),
		Command:     task.Command,
		CreatedAt:   task.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:   task.UpdatedAt.Format(time.RFC3339Nano),
	}

	if task.Schema != nil {
		schema, err := structpb.NewStruct(task.Schema)
		if err != nil {
			return nil, err
		}
		out.Schema = schema
	}

	return out, nil
}

func jobToProto(job models.Job) (*kritenv1.Job, error) {
	out := &kritenv1.Job{
		Id:             job.ID.String(),
		Name:           job.Name,
		TaskId:         job.TaskID.String(),
		TaskName:       job.TaskName,
		Owner:          job.Owner,
		StartTime:      job.StartTime,
		CompletionTime: job.CompletionTime,
		Failed:         job.Failed,
		Completed:      job.Completed,
		Status:         job.Status,
		FailReason:     job.FailReason,
		Stdout:         job.Stdout,
		CreatedAt:      job.CreatedAt.Format(time.RFC3339Nano),
		UpdatedAt:      job.UpdatedAt.Format(time.RFC3339Nano),
	}

	if job.JsonData != nil {
		data, err := structpb.NewStruct(job.JsonData)
		if err != nil {
			return nil, err
		}
		out.JsonData = data
	}

	return out, nil
}

// jobEvent builds a status event. json_data is only set by the caller on the
// terminal event.
func jobEvent(job models.Job, terminal bool) *kritenv1.JobEvent {
	return &kritenv1.JobEvent{
		JobId:          job.ID.String(),
		Status:         job.Status,
		Failed:         job.Failed,
		Completed:      job.Completed,
		FailReason:     job.FailReason,
		CompletionTime: job.CompletionTime,
		Terminal:       terminal,
	}
}

func parseID(raw string, resource string) (uuid.UUID, error) {
	id, err := uuid.FromString(raw)
	if err != nil {
		return uuid.Nil, status.Error(codes.InvalidArgument, "invalid "+resource+" id format")
	}
	return id, nil
}
