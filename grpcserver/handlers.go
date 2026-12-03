package grpcserver

import (
	"context"
	"encoding/json"

	"github.com/kriten-io/kriten/models"
	kritenv1 "github.com/kriten-io/kriten/proto/kriten/v1"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const defaultPageLimit = 100

func (s *Server) ListTasks(ctx context.Context, req *kritenv1.ListTasksRequest) (*kritenv1.ListTasksResponse, error) {
	if req.Limit < 0 || req.Offset < 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid query parameters")
	}

	limit := int(req.Limit)
	if limit == 0 {
		limit = defaultPageLimit
	}

	authList, err := s.authorisationList(callerFrom(ctx), "tasks")
	if err != nil {
		return nil, err
	}

	tasks, total, err := s.tasks.ListTasks(authList, models.TaskQueryParams{
		Limit:  limit,
		Offset: int(req.Offset),
		Name:   req.Name,
	})
	if err != nil {
		return nil, toStatus(err)
	}

	resp := &kritenv1.ListTasksResponse{Total: int32(total)}
	for _, task := range tasks {
		pb, err := taskToProto(task)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		resp.Tasks = append(resp.Tasks, pb)
	}

	return resp, nil
}

func (s *Server) RunTask(ctx context.Context, req *kritenv1.RunTaskRequest) (*kritenv1.Job, error) {
	meta := callerFrom(ctx)

	taskID, err := parseID(req.TaskId, "task")
	if err != nil {
		return nil, err
	}

	if err := s.authorise(meta, "tasks", taskID.String(), "execute"); err != nil {
		return nil, err
	}

	extraVars := "{}"
	if req.ExtraVars != nil {
		payload, err := json.Marshal(req.ExtraVars.AsMap())
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, "invalid extra vars")
		}
		extraVars = string(payload)
	}

	job, err := s.tasks.RunTask(meta, meta.UserName, taskID, extraVars)
	if err != nil {
		return nil, toStatus(err)
	}

	pb, err := jobToProto(job)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return pb, nil
}

func (s *Server) ListJobs(ctx context.Context, req *kritenv1.ListJobsRequest) (*kritenv1.ListJobsResponse, error) {
	if req.Limit < 0 || req.Offset < 0 {
		return nil, status.Error(codes.InvalidArgument, "invalid query parameters")
	}
	switch req.Status {
	case "", "running", "completed", "failed":
	default:
		return nil, status.Error(codes.InvalidArgument, "status must be running, completed or failed")
	}

	limit := int(req.Limit)
	if limit == 0 {
		limit = defaultPageLimit
	}

	authList, err := s.authorisationList(callerFrom(ctx), "jobs")
	if err != nil {
		return nil, err
	}

	jobs, total, err := s.jobs.ListJobs(authList, models.JobQueryParams{
		Limit:  limit,
		Offset: int(req.Offset),
		Owner:  req.Owner,
		Status: req.Status,
		Name:   req.Name,
	})
	if err != nil {
		return nil, toStatus(err)
	}

	resp := &kritenv1.ListJobsResponse{Total: int32(total)}
	for _, job := range jobs {
		pb, err := jobToProto(job)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		resp.Jobs = append(resp.Jobs, pb)
	}

	return resp, nil
}

func (s *Server) GetJob(ctx context.Context, req *kritenv1.GetJobRequest) (*kritenv1.Job, error) {
	jobID, err := parseID(req.Id, "job")
	if err != nil {
		return nil, err
	}

	if err := s.authoriseJob(callerFrom(ctx), jobID); err != nil {
		return nil, err
	}

	job, err := s.jobs.GetJob(jobID)
	if err != nil {
		return nil, toStatus(err)
	}

	pb, err := jobToProto(job)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return pb, nil
}
