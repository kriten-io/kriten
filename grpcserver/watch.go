package grpcserver

import (
	"context"
	"time"

	"github.com/kriten-io/kriten/models"
	kritenv1 "github.com/kriten-io/kriten/proto/kriten/v1"

	uuid "github.com/satori/go.uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// WatchJob streams status changes for a job until it finishes, the stream
// reaches WATCH_MAX_DURATION, or the client goes away. Postgres is the source
// of truth: the job worker writes status and this loop reads it, so any API
// replica can serve the stream.
func (s *Server) WatchJob(req *kritenv1.WatchJobRequest, stream kritenv1.KritenService_WatchJobServer) error {
	parent := stream.Context()

	jobID, err := parseID(req.Id, "job")
	if err != nil {
		return err
	}
	if err := s.authoriseJob(callerFrom(parent), jobID); err != nil {
		return err
	}

	job, err := s.jobs.GetJobStatus(jobID)
	if err != nil {
		return toStatus(err)
	}
	if job.Status != "running" {
		return s.sendTerminal(stream, jobID)
	}

	if err := stream.Send(jobEvent(job, false)); err != nil {
		return err
	}
	last := job

	ctx, cancel := context.WithTimeout(parent, time.Duration(s.conf.Watch.MaxDuration)*time.Second)
	defer cancel()

	ticker := time.NewTicker(time.Duration(s.conf.Watch.Interval) * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			if parent.Err() != nil {
				return status.FromContextError(parent.Err()).Err()
			}
			return status.Error(codes.DeadlineExceeded, "watch duration exceeded: call GetJob, and watch again if the job is still running")
		case <-ticker.C:
			if err := s.checkWatchAccess(parent, jobID); err != nil {
				return err
			}

			current, err := s.jobs.GetJobStatus(jobID)
			if err != nil {
				return toStatus(err)
			}
			if current.Status != "running" {
				return s.sendTerminal(stream, jobID)
			}

			if statusChanged(last, current) {
				if err := stream.Send(jobEvent(current, false)); err != nil {
					return err
				}
				last = current
			}
		}
	}
}

// checkWatchAccess repeats authentication and authorisation on each tick, so a
// revoked token or removed permission ends the stream.
func (s *Server) checkWatchAccess(ctx context.Context, jobID uuid.UUID) error {
	meta, err := s.authenticate(ctx)
	if err != nil {
		return err
	}
	return s.authoriseJob(meta, jobID)
}

// sendTerminal sends the final event with json_data. stdout is not streamed;
// clients read it with GetJob.
func (s *Server) sendTerminal(stream kritenv1.KritenService_WatchJobServer, jobID uuid.UUID) error {
	job, err := s.jobs.GetJob(jobID)
	if err != nil {
		return toStatus(err)
	}

	event := jobEvent(job, true)
	if job.JsonData != nil {
		data, err := structpb.NewStruct(job.JsonData)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		event.JsonData = data
	}

	return stream.Send(event)
}

func statusChanged(a models.Job, b models.Job) bool {
	return a.Status != b.Status ||
		a.Failed != b.Failed ||
		a.Completed != b.Completed ||
		a.FailReason != b.FailReason ||
		a.CompletionTime != b.CompletionTime
}
