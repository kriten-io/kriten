package grpcserver

import (
	"context"
	"log"
	"strings"

	"github.com/kriten-io/kriten/config"
	"github.com/kriten-io/kriten/helpers"
	"github.com/kriten-io/kriten/models"
	kritenv1 "github.com/kriten-io/kriten/proto/kriten/v1"
	"github.com/kriten-io/kriten/services"

	uuid "github.com/satori/go.uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
)

type callerKey struct{}

// Server implements KritenService on top of the same services the REST API
// uses. Authentication runs in interceptors; each handler authorises the
// caller against the resource it touches, as the REST routes do.
type Server struct {
	kritenv1.UnimplementedKritenServiceServer
	tasks services.TaskService
	jobs  services.JobService
	auth  services.AuthService
	conf  config.Config
}

func NewServer(ts services.TaskService, js services.JobService, as services.AuthService, conf config.Config) *Server {
	return &Server{
		tasks: ts,
		jobs:  js,
		auth:  as,
		conf:  conf,
	}
}

// GRPCServer returns a gRPC server with KritenService registered and the
// authentication interceptors installed.
func (s *Server) GRPCServer() *grpc.Server {
	srv := grpc.NewServer(
		grpc.ChainUnaryInterceptor(s.unaryAuth),
		grpc.ChainStreamInterceptor(s.streamAuth),
	)
	kritenv1.RegisterKritenServiceServer(srv, s)
	if s.conf.GRPC.Reflection {
		reflection.Register(srv)
	}
	return srv
}

func (s *Server) unaryAuth(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	meta, err := s.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	return handler(withCaller(ctx, meta), req)
}

type authStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (a authStream) Context() context.Context {
	return a.ctx
}

func (s *Server) streamAuth(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	meta, err := s.authenticate(ss.Context())
	if err != nil {
		return err
	}
	return handler(srv, authStream{ServerStream: ss, ctx: withCaller(ss.Context(), meta)})
}

// authenticate resolves the caller from request metadata with the same
// credentials as the REST API: a token key holding an API token, or an
// authorization Bearer value holding a JWT or an API token.
func (s *Server) authenticate(ctx context.Context) (models.AuditMetadata, error) {
	md, _ := metadata.FromIncomingContext(ctx)

	if token := strings.TrimSpace(firstValue(md, "token")); token != "" {
		owner, err := s.auth.ValidateAPIToken(token)
		if err != nil {
			return models.AuditMetadata{}, status.Error(codes.Unauthenticated, err.Error())
		}
		return models.AuditMetadata{UserID: owner.ID, UserName: owner.Username, Provider: owner.Provider}, nil
	}

	bearer := bearerToken(firstValue(md, "authorization"))
	if bearer == "" {
		return models.AuditMetadata{}, status.Error(codes.Unauthenticated, "authenticate with a token metadata key or authorization: Bearer <token>")
	}

	if strings.Count(bearer, ".") == 2 {
		if claims, err := helpers.ValidateJWTToken(bearer, s.conf.JWT); err == nil {
			return models.AuditMetadata{UserID: claims.UserID, UserName: claims.Username, Provider: claims.Provider}, nil
		}
	}

	owner, err := s.auth.ValidateAPIToken(bearer)
	if err != nil {
		return models.AuditMetadata{}, status.Error(codes.Unauthenticated, err.Error())
	}
	return models.AuditMetadata{UserID: owner.ID, UserName: owner.Username, Provider: owner.Provider}, nil
}

// authorise checks one access level on one resource, as AuthorizationMiddleware does.
func (s *Server) authorise(meta models.AuditMetadata, resource string, resourceName string, access string) error {
	allowed, err := s.auth.IsAutorised(&models.Authorization{
		UserID:       meta.UserID,
		Provider:     meta.Provider,
		Resource:     resource,
		ResourceName: resourceName,
		Access:       access,
	})
	if err != nil {
		log.Println(err)
		return status.Error(codes.Internal, "internal server error")
	}
	if !allowed {
		return status.Error(codes.PermissionDenied, services.ErrSvcForbidden.Error())
	}
	return nil
}

// authoriseJob checks read access on a job through its task, as the REST job routes do.
func (s *Server) authoriseJob(meta models.AuditMetadata, jobID uuid.UUID) error {
	taskID, err := s.auth.GetJobTaskID(jobID)
	if err != nil {
		return toStatus(err)
	}
	return s.authorise(meta, "jobs", taskID.String(), "read")
}

// authorisationList returns the task IDs the caller may see for a resource.
func (s *Server) authorisationList(meta models.AuditMetadata, resource string) ([]string, error) {
	authList, err := s.auth.GetAuthorizationList(&models.Authorization{
		UserID:   meta.UserID,
		Provider: meta.Provider,
		Resource: resource,
	})
	if err != nil {
		log.Println(err)
		return nil, status.Error(codes.Internal, "internal server error")
	}
	return authList, nil
}

func withCaller(ctx context.Context, meta models.AuditMetadata) context.Context {
	return context.WithValue(ctx, callerKey{}, meta)
}

func callerFrom(ctx context.Context) models.AuditMetadata {
	meta, _ := ctx.Value(callerKey{}).(models.AuditMetadata)
	return meta
}

func firstValue(md metadata.MD, key string) string {
	values := md.Get(key)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

// bearerToken returns the credential from an Authorization value with the
// "Bearer" scheme, matched case-insensitively.
func bearerToken(header string) string {
	scheme, value, found := strings.Cut(strings.TrimSpace(header), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return strings.TrimSpace(value)
}
