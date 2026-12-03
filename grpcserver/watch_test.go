package grpcserver

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/models"
	kritenv1 "github.com/kriten-io/kriten/proto/kriten/v1"
	"github.com/kriten-io/kriten/services"

	uuid "github.com/satori/go.uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

const testToken = "kri_test_token"

type fakeAuth struct {
	services.AuthService
	user   models.User
	taskID uuid.UUID
}

func (f *fakeAuth) ValidateAPIToken(token string) (models.User, error) {
	if token != testToken {
		return models.User{}, errors.New("invalid token")
	}
	return f.user, nil
}

func (f *fakeAuth) GetJobTaskID(uuid.UUID) (uuid.UUID, error) {
	return f.taskID, nil
}

func (f *fakeAuth) IsAutorised(*models.Authorization) (bool, error) {
	return true, nil
}

// fakeJobs returns the scripted states in order, then keeps returning the last one.
type fakeJobs struct {
	services.JobService
	mu     sync.Mutex
	states []models.Job
	final  models.Job
	next   int
}

func (f *fakeJobs) GetJobStatus(uuid.UUID) (models.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	state := f.states[len(f.states)-1]
	if f.next < len(f.states) {
		state = f.states[f.next]
		f.next++
	}
	return state, nil
}

func (f *fakeJobs) GetJob(uuid.UUID) (models.Job, error) {
	return f.final, nil
}

func startTestServer(t *testing.T, jobs services.JobService, watchInterval int) kritenv1.KritenServiceClient {
	t.Helper()

	conf := config.Config{}
	conf.Watch = config.WatchConfig{Interval: watchInterval, MaxDuration: 30}

	auth := &fakeAuth{user: models.User{ID: uuid.NewV4(), Username: "tester", Provider: "local"}, taskID: uuid.NewV4()}
	srv := NewServer(nil, jobs, auth, conf).GRPCServer()

	lis := bufconn.Listen(1 << 20)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return kritenv1.NewKritenServiceClient(conn)
}

func authedContext(token string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "token", token)
}

func TestWatchJobStreamsChangesAndTerminalEvent(t *testing.T) {
	jobID := uuid.NewV4()
	running := models.Job{ID: jobID, Status: "running"}
	retrying := models.Job{ID: jobID, Status: "running", FailReason: "retrying clone"}
	completed := models.Job{ID: jobID, Status: "completed", Completed: 1, CompletionTime: "done"}
	completed.JsonData = map[string]interface{}{"result": "ok"}

	jobs := &fakeJobs{
		states: []models.Job{running, running, retrying, retrying, completed},
		final:  completed,
	}
	client := startTestServer(t, jobs, 1)

	stream, err := client.WatchJob(authedContext(testToken), &kritenv1.WatchJobRequest{Id: jobID.String()})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	var events []*kritenv1.JobEvent
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("recv: %v", err)
		}
		events = append(events, ev)
	}

	if len(events) != 3 {
		t.Fatalf("expected snapshot, change and terminal events, got %d", len(events))
	}
	if events[0].Terminal || events[0].Status != "running" {
		t.Fatalf("first event should be a running snapshot, got %+v", events[0])
	}
	if events[1].Terminal || events[1].FailReason != "retrying clone" {
		t.Fatalf("second event should report the change, got %+v", events[1])
	}
	last := events[2]
	if !last.Terminal || last.Status != "completed" || last.Completed != 1 {
		t.Fatalf("last event should be terminal and completed, got %+v", last)
	}
	if got := last.JsonData.AsMap()["result"]; got != "ok" {
		t.Fatalf("terminal event should carry json_data, got %v", last.JsonData.AsMap())
	}
}

func TestWatchJobTerminalSnapshotClosesImmediately(t *testing.T) {
	jobID := uuid.NewV4()
	done := models.Job{ID: jobID, Status: "failed", Failed: 1, FailReason: "boom"}

	client := startTestServer(t, &fakeJobs{states: []models.Job{done}, final: done}, 1)

	stream, err := client.WatchJob(authedContext(testToken), &kritenv1.WatchJobRequest{Id: jobID.String()})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	ev, err := stream.Recv()
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if !ev.Terminal || ev.Status != "failed" || ev.FailReason != "boom" {
		t.Fatalf("expected terminal failed event, got %+v", ev)
	}
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream should close after the terminal event, got %v", err)
	}
}

func TestWatchJobRejectsUnauthenticatedCalls(t *testing.T) {
	client := startTestServer(t, &fakeJobs{}, 1)

	for name, ctx := range map[string]context.Context{
		"no credentials": context.Background(),
		"bad token":      authedContext("kri_wrong"),
	} {
		stream, err := client.WatchJob(ctx, &kritenv1.WatchJobRequest{Id: uuid.NewV4().String()})
		if err != nil {
			t.Fatalf("%s: watch: %v", name, err)
		}
		_, err = stream.Recv()
		if status.Code(err) != codes.Unauthenticated {
			t.Fatalf("%s: expected Unauthenticated, got %v", name, err)
		}
	}
}

func TestWatchJobRejectsInvalidID(t *testing.T) {
	client := startTestServer(t, &fakeJobs{}, 1)

	stream, err := client.WatchJob(authedContext(testToken), &kritenv1.WatchJobRequest{Id: "not-a-uuid"})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}
	_, err = stream.Recv()
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument, got %v", err)
	}
}

func TestToStatusMapsServiceErrors(t *testing.T) {
	cases := map[error]codes.Code{
		services.ErrSvcObjNotFound:          codes.NotFound,
		services.ErrSvcForbidden:            codes.PermissionDenied,
		services.ErrSvcObjExists:            codes.AlreadyExists,
		services.ErrSvcObjInUse:             codes.FailedPrecondition,
		services.ErrSvcTaskSchemaValidation: codes.InvalidArgument,
		errors.New("database is down"):      codes.Internal,
	}

	for in, want := range cases {
		if got := status.Code(toStatus(in)); got != want {
			t.Errorf("toStatus(%v) = %v, want %v", in, got, want)
		}
	}
}
