package platform

import (
	"context"
	"net"

	"github.com/btkostner/infrastructure/images/opencode-sessions/internal/session"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Scaler serves KEDA's stock external-scaler protobuf API over gRPC.
type Scaler struct {
	UnimplementedExternalScalerServer
	sessions  *session.Store
	namespace string
}

func NewScaler(store *session.Store, namespace string) *Scaler {
	return &Scaler{sessions: store, namespace: namespace}
}

func (s *Scaler) Run(ctx context.Context) error {
	listener, err := net.Listen("tcp", ":9090")
	if err != nil {
		return err
	}
	server := grpc.NewServer()
	RegisterExternalScalerServer(server, s)
	go func() {
		<-ctx.Done()
		server.GracefulStop()
	}()
	err = server.Serve(listener)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (s *Scaler) IsActive(ctx context.Context, ref *ScaledObjectRef) (*IsActiveResponse, error) {
	root, err := s.root(ctx, ref)
	if err != nil {
		return nil, err
	}
	active, err := s.sessions.Demand(ctx, root.ID)
	return &IsActiveResponse{Result: active}, err
}

func (s *Scaler) StreamIsActive(_ *ScaledObjectRef, _ grpc.ServerStreamingServer[IsActiveResponse]) error {
	return status.Error(codes.Unimplemented, "durable demand is polled by KEDA")
}

func (s *Scaler) GetMetricSpec(context.Context, *ScaledObjectRef) (*GetMetricSpecResponse, error) {
	return &GetMetricSpecResponse{MetricSpecs: []*MetricSpec{{MetricName: "opencode_durable_demand", TargetSize: 1, TargetSizeFloat: 1}}}, nil
}

func (s *Scaler) GetMetrics(ctx context.Context, req *GetMetricsRequest) (*GetMetricsResponse, error) {
	root, err := s.root(ctx, req.GetScaledObjectRef())
	if err != nil {
		return nil, err
	}
	active, err := s.sessions.Demand(ctx, root.ID)
	value := int64(0)
	if active {
		value = 1
	}
	return &GetMetricsResponse{MetricValues: []*MetricValue{{MetricName: req.GetMetricName(), MetricValue: value, MetricValueFloat: float64(value)}}}, err
}

func (s *Scaler) StreamMetricSpec(*ScaledObjectRef, grpc.ServerStreamingServer[GetMetricSpecResponse]) error {
	return status.Error(codes.Unimplemented, "metric spec is constant")
}

func (s *Scaler) root(ctx context.Context, ref *ScaledObjectRef) (session.Root, error) {
	if ref == nil {
		return session.Root{}, status.Error(codes.InvalidArgument, "missing ScaledObject reference")
	}
	if ref.GetNamespace() != s.namespace {
		return session.Root{}, status.Error(codes.NotFound, "wrong scale target namespace")
	}
	return s.sessions.RootByResourceName(ctx, ref.GetName())
}
