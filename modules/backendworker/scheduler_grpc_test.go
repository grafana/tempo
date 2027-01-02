package backendworker

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gogo/status"
	"github.com/grafana/dskit/backoff"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/grafana/tempo/v3/pkg/tempopb"
)

// Exercise the status conversion across gRPC before the worker classifies the report error.
func TestWorkerDropsUnknownJobOverGRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	scheduler := &unknownJobScheduler{stop: cancel}
	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	tempopb.RegisterBackendSchedulerServer(server, scheduler)
	defer server.Stop()
	go func() {
		if err := server.Serve(listener); err != nil {
			t.Errorf("serve scheduler: %v", err)
		}
	}()

	conn, err := grpc.NewClient("passthrough:///scheduler",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}))
	require.NoError(t, err)
	defer conn.Close()

	w := &BackendWorker{
		cfg:              Config{Backoff: backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: time.Millisecond}},
		backendScheduler: tempopb.NewBackendSchedulerClient(conn),
	}
	retries := testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues())
	dropped := testutil.ToFloat64(metricWorkerJobsDropped)
	require.NoError(t, w.running(ctx))
	require.EqualValues(t, 2, scheduler.polls.Load(), "worker must poll again after NotFound")
	require.EqualValues(t, 1, scheduler.reports.Load(), "worker must report the job only once")
	require.Equal(t, retries, testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues()))
	require.Equal(t, dropped+1, testutil.ToFloat64(metricWorkerJobsDropped))
}

type unknownJobScheduler struct {
	tempopb.UnimplementedBackendSchedulerServer
	stop    context.CancelFunc
	polls   atomic.Int32
	reports atomic.Int32
}

func (s *unknownJobScheduler) Next(context.Context, *tempopb.NextJobRequest) (*tempopb.NextJobResponse, error) {
	if s.polls.Add(1) == 1 {
		// An empty tenant makes the worker report FAILED without accessing storage.
		return &tempopb.NextJobResponse{JobId: "lost", Type: tempopb.JobType_JOB_TYPE_COMPACTION}, nil
	}
	s.stop()
	return nil, status.Error(codes.NotFound, "no jobs found")
}

func (s *unknownJobScheduler) UpdateJob(_ context.Context, req *tempopb.UpdateJobStatusRequest) (*tempopb.UpdateJobStatusResponse, error) {
	s.reports.Add(1)
	if req.JobId != "lost" || req.Status != tempopb.JobStatus_JOB_STATUS_FAILED {
		return nil, status.Error(codes.InvalidArgument, "unexpected job report")
	}
	return nil, status.Error(codes.NotFound, "job not found")
}
