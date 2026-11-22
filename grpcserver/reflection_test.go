package grpcserver

import (
	"context"
	"net"
	"testing"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/models"

	uuid "github.com/satori/go.uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func startReflectionServer(t *testing.T, reflectionEnabled bool) *grpc.ClientConn {
	t.Helper()

	conf := config.Config{}
	conf.GRPC.Reflection = reflectionEnabled
	auth := &fakeAuth{user: models.User{ID: uuid.NewV4(), Username: "tester", Provider: "local"}, taskID: uuid.NewV4()}
	srv := NewServer(nil, &fakeJobs{}, auth, conf).GRPCServer()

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

	return conn
}

// listServices asks the reflection service for the services the server exposes.
func listServices(ctx context.Context, conn *grpc.ClientConn) ([]string, error) {
	stream, err := grpc_reflection_v1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{ListServices: "*"},
	}); err != nil {
		return nil, err
	}
	resp, err := stream.Recv()
	if err != nil {
		return nil, err
	}

	var names []string
	for _, svc := range resp.GetListServicesResponse().GetService() {
		names = append(names, svc.GetName())
	}
	return names, nil
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func TestReflectionEnabledListsServicesForAuthenticatedCallers(t *testing.T) {
	conn := startReflectionServer(t, true)

	names, err := listServices(authedContext(testToken), conn)
	if err != nil {
		t.Fatalf("list services: %v", err)
	}
	if !contains(names, "kriten.v1.KritenService") {
		t.Fatalf("expected KritenService in %v", names)
	}
}

func TestReflectionRequiresAuthentication(t *testing.T) {
	conn := startReflectionServer(t, true)

	_, err := listServices(context.Background(), conn)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated without credentials, got %v", err)
	}
}

func TestReflectionDisabledByDefault(t *testing.T) {
	conn := startReflectionServer(t, false)

	_, err := listServices(authedContext(testToken), conn)
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("expected reflection to be unimplemented when disabled, got %v", err)
	}
}
