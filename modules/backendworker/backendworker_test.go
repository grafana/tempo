package backendworker

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/gogo/status"
	"github.com/google/uuid"
	"github.com/grafana/dskit/backoff"
	"github.com/grafana/dskit/flagext"
	"github.com/grafana/dskit/kv"
	"github.com/grafana/dskit/services"
	backendscheduler_client "github.com/grafana/tempo/v3/modules/backendscheduler/client"
	"github.com/grafana/tempo/v3/modules/overrides"
	"github.com/grafana/tempo/v3/modules/storage"
	"github.com/grafana/tempo/v3/pkg/model"
	"github.com/grafana/tempo/v3/pkg/tempopb"
	"github.com/grafana/tempo/v3/pkg/util/test"
	"github.com/grafana/tempo/v3/tempodb"
	"github.com/grafana/tempo/v3/tempodb/backend"
	"github.com/grafana/tempo/v3/tempodb/backend/local"
	"github.com/grafana/tempo/v3/tempodb/encoding"
	"github.com/grafana/tempo/v3/tempodb/encoding/common"
	"github.com/grafana/tempo/v3/tempodb/wal"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
)

var tenant = "test-tenant"

func TestWorker(t *testing.T) {
	limitCfg := overrides.Config{}
	limitCfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	workerCfg, schedulerClientCfg, overridesSvc, scheduler, store := setupDependencies(ctx, t, limitCfg)

	w, err := New(workerCfg, schedulerClientCfg, store, overridesSvc, prometheus.DefaultRegisterer)
	require.NoError(t, err)
	require.NotNil(t, w)

	w.backendScheduler = scheduler

	err = w.processJobs(ctx, ctx)
	require.Error(t, err, "no jobs found")

	w.backendScheduler = &mockScheduler{
		next:      nextFuncWithJob(store, tenant),
		updateJob: updateJobNoop,
	}

	err = w.processJobs(ctx, ctx)
	require.NoError(t, err)

	err = services.StopAndAwaitTerminated(ctx, w)
	require.NoError(t, err)
}

func TestIsExpectedSchedulerError(t *testing.T) {
	tests := []struct {
		name          string
		err           error
		expectedCodes []codes.Code
		want          bool
	}{
		{
			name:          "expected not found",
			err:           status.Error(codes.NotFound, "no jobs found"),
			expectedCodes: []codes.Code{codes.NotFound},
			want:          true,
		},
		{
			name:          "unexpected not found",
			err:           status.Error(codes.NotFound, "job not found"),
			expectedCodes: []codes.Code{codes.Unavailable},
			want:          false,
		},
		{
			name:          "non gRPC error",
			err:           assert.AnError,
			expectedCodes: []codes.Code{codes.NotFound},
			want:          false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isExpectedSchedulerError(tt.err, tt.expectedCodes))
		})
	}
}

func setupDependencies(ctx context.Context, t *testing.T, limits overrides.Config) (Config, backendscheduler_client.Config, overrides.Service, *mockScheduler, storage.Store) {
	t.Helper()

	var (
		workerConfig Config
		clientConfig backendscheduler_client.Config
	)
	flagext.DefaultValues(&clientConfig)

	f := flag.NewFlagSet("", flag.PanicOnError)
	workerConfig.RegisterFlagsAndApplyDefaults("backendworker", f)

	workerConfig.BackendSchedulerAddr = "localhost:1234"
	workerConfig.Ring.KVStore.Store = "inmemory"
	workerConfig.Ring.KVStore.Mock = nil
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	netWorkInteraces := make([]string, len(ifaces))
	for i, iface := range ifaces {
		netWorkInteraces[i] = iface.Name
	}
	workerConfig.Ring.InstanceInterfaceNames = netWorkInteraces

	overrides, err := overrides.NewOverrides(limits, nil, prometheus.DefaultRegisterer)
	require.NoError(t, err)

	scheduler := &mockScheduler{
		next:      nextNoop,
		updateJob: updateJobNoop,
	}

	store, _, _ := newStore(ctx, t, t.TempDir())
	cutTestBlocks(t, store, tenant, 10, 10)

	time.Sleep(200 * time.Millisecond)

	return workerConfig, clientConfig, overrides, scheduler, store
}

var _ tempopb.BackendSchedulerClient = (*mockScheduler)(nil)

type mockScheduler struct {
	grpc_health_v1.HealthClient
	// next mock to be overridden in test scenarios if needed
	next func(ctx context.Context, in *tempopb.NextJobRequest, opts ...grpc.CallOption) (*tempopb.NextJobResponse, error)
	// next mock to be overridden in test scenarios if needed
	updateJob func(ctx context.Context, in *tempopb.UpdateJobStatusRequest, opts ...grpc.CallOption) (*tempopb.UpdateJobStatusResponse, error)
}

func (i *mockScheduler) Next(ctx context.Context, req *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
	return i.next(ctx, req)
}

func (i *mockScheduler) UpdateJob(ctx context.Context, req *tempopb.UpdateJobStatusRequest, _ ...grpc.CallOption) (*tempopb.UpdateJobStatusResponse, error) {
	return i.updateJob(ctx, req)
}

func (i *mockScheduler) SubmitRedaction(_ context.Context, _ *tempopb.SubmitRedactionRequest, _ ...grpc.CallOption) (*tempopb.SubmitRedactionResponse, error) {
	return &tempopb.SubmitRedactionResponse{}, nil
}

func nextNoop(_ context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
	return &tempopb.NextJobResponse{}, nil
}

func updateJobNoop(_ context.Context, _ *tempopb.UpdateJobStatusRequest, _ ...grpc.CallOption) (*tempopb.UpdateJobStatusResponse, error) {
	return &tempopb.UpdateJobStatusResponse{}, nil
}

func nextFuncWithJob(store storage.Store, tenant string) func(context.Context, *tempopb.NextJobRequest, ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
	var input []string

	metas := store.BlockMetas(tenant)
	for _, meta := range metas {
		input = append(input, meta.BlockID.String())
		if len(input) == 4 {
			break
		}
	}

	if len(input) == 0 {
		return nextNoop
	}

	return func(_ context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
		return &tempopb.NextJobResponse{
			JobId: uuid.New().String(),
			Type:  tempopb.JobType_JOB_TYPE_COMPACTION,
			Detail: tempopb.JobDetail{
				Tenant: tenant,
				Compaction: &tempopb.CompactionDetail{
					Input: input,
				},
			},
		}, nil
	}
}

func newStore(ctx context.Context, t testing.TB, tmpDir string) (storage.Store, backend.RawReader, backend.RawWriter) {
	rr, ww, _, err := local.New(&local.Config{
		Path: tmpDir + "/traces",
	})
	require.NoError(t, err)

	return newStoreWithLogger(ctx, t, test.NewTestingLogger(t), tmpDir), rr, ww
}

func newStoreWithLogger(ctx context.Context, t testing.TB, log log.Logger, tmpDir string) storage.Store {
	s, err := storage.NewStore(storage.Config{
		Trace: tempodb.Config{
			Backend: backend.Local,
			Local: &local.Config{
				Path: tmpDir + "/traces",
			},
			Block: &common.BlockConfig{
				BloomFP:             0.01,
				BloomShardSizeBytes: 100_000,
				Version:             encoding.LatestEncoding().Version(),
			},
			WAL: &wal.Config{
				Filepath: tmpDir + "/wal",
			},
			BlocklistPoll: 100 * time.Millisecond,
		},
	}, nil, log)
	require.NoError(t, err)

	// The store service is never started, so only cancel + Shutdown joins the poller.
	ctx, cancel := context.WithCancel(ctx)
	s.EnablePolling(ctx, &ownsEverythingSharder{})

	t.Cleanup(func() {
		cancel()
		s.Shutdown()
	})
	return s
}

func cutTestBlocks(t testing.TB, w tempodb.Writer, tenantID string, blockCount int, recordCount int) []common.BackendBlock {
	blocks := make([]common.BackendBlock, 0)
	dec := model.MustNewSegmentDecoder(model.CurrentEncoding)

	wal := w.WAL()
	for i := 0; i < blockCount; i++ {
		meta := &backend.BlockMeta{BlockID: backend.NewUUID(), TenantID: tenantID}
		head, err := wal.NewBlock(meta, model.CurrentEncoding)
		require.NoError(t, err)

		for j := 0; j < recordCount; j++ {
			id := makeTraceID(i, j)
			tr := test.MakeTrace(1, id)
			now := uint32(time.Now().Unix())
			writeTraceToWal(t, head, dec, id, tr, now, now)
		}

		b, err := w.CompleteBlock(context.Background(), head)
		require.NoError(t, err)
		blocks = append(blocks, b)
	}

	return blocks
}

func makeTraceID(i int, j int) []byte {
	id := make([]byte, 16)
	binary.LittleEndian.PutUint64(id, uint64(i))
	binary.LittleEndian.PutUint64(id[8:], uint64(j))
	return id
}

func writeTraceToWal(t require.TestingT, b common.WALBlock, dec model.SegmentDecoder, id common.ID, tr *tempopb.Trace, start, end uint32) {
	b1, err := dec.PrepareForWrite(tr, 0, 0)
	require.NoError(t, err)

	b2, err := dec.ToObject([][]byte{b1})
	require.NoError(t, err)

	err = b.Append(id, b2, start, end, true)
	require.NoError(t, err, "unexpected error writing req")
}

// TestProcessRedactionJobMissingBlockObservable verifies that a redaction job
// whose target block is absent from the live blocklist is counted (and logged),
// rather than silently completing as a no-op. The completion stays non-fatal —
// the scheduler's coverage logic is responsible for re-targeting moved blocks —
// but the event must be observable.
func TestProcessRedactionJobMissingBlockObservable(t *testing.T) {
	limitCfg := overrides.Config{}
	limitCfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerCfg, schedulerClientCfg, overridesSvc, _, store := setupDependencies(ctx, t, limitCfg)

	w, err := New(workerCfg, schedulerClientCfg, store, overridesSvc, prometheus.NewRegistry())
	require.NoError(t, err)
	w.backendScheduler = &mockScheduler{updateJob: updateJobNoop}

	before := testutil.ToFloat64(metricRedactionBlockMissing.WithLabelValues(tenant))
	err = w.processRedactionJob(ctx, &tempopb.NextJobResponse{
		JobId: "job-missing-block",
		Detail: tempopb.JobDetail{
			Tenant:    tenant,
			Redaction: &tempopb.RedactionDetail{BlockId: uuid.New().String()},
		},
	})
	require.NoError(t, err, "a missing block must complete as a non-fatal no-op")
	after := testutil.ToFloat64(metricRedactionBlockMissing.WithLabelValues(tenant))
	require.Equal(t, before+1, after, "a missing redaction block must be counted, not silently dropped")
}

// TestLastSuccessfulJobTimestamp verifies that the worker records when it last finished a job of each
// type successfully. A job that fails must not refresh the timestamp, so a worker whose jobs all fail
// shows as stale on dashboards instead of healthy.
func TestLastSuccessfulJobTimestamp(t *testing.T) {
	limitCfg := overrides.Config{}
	limitCfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerCfg, schedulerClientCfg, overridesSvc, _, store := setupDependencies(ctx, t, limitCfg)

	w, err := New(workerCfg, schedulerClientCfg, store, overridesSvc, prometheus.NewRegistry())
	require.NoError(t, err)

	nextJob := func(resp *tempopb.NextJobResponse) func(context.Context, *tempopb.NextJobRequest, ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
		return func(_ context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
			return resp, nil
		}
	}

	tests := []struct {
		name      string
		job       *tempopb.NextJobResponse
		wantErr   bool
		wantIsSet bool
	}{
		{
			name: "failed job does not set the timestamp",
			job: &tempopb.NextJobResponse{
				JobId: uuid.New().String(),
				Type:  tempopb.JobType_JOB_TYPE_COMPACTION,
			},
			wantErr: true,
		},
		{
			name: "succeeded job sets the timestamp",
			job: &tempopb.NextJobResponse{
				JobId:  uuid.New().String(),
				Type:   tempopb.JobType_JOB_TYPE_RETENTION,
				Detail: tempopb.JobDetail{Tenant: tenant},
			},
			wantIsSet: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metricWorkerLastSuccessfulJobTimestamp.Reset() // isolate from other tests in this package
			w.backendScheduler = &mockScheduler{next: nextJob(tt.job), updateJob: updateJobNoop}

			before := time.Now()
			err := w.processJobs(ctx, ctx)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			if !tt.wantIsSet {
				require.Equal(t, 0, testutil.CollectAndCount(metricWorkerLastSuccessfulJobTimestamp))
				return
			}

			require.Equal(t, 1, testutil.CollectAndCount(metricWorkerLastSuccessfulJobTimestamp))
			got := testutil.ToFloat64(metricWorkerLastSuccessfulJobTimestamp.WithLabelValues(tt.job.Type.String()))
			require.GreaterOrEqual(t, got, float64(before.Unix()))
			require.LessOrEqual(t, got, float64(time.Now().Unix()+1))
		})
	}
}

// TestWorkerDropsJobUnknownToScheduler verifies that a worker whose job the scheduler no longer
// knows (UpdateJob answers NotFound, for example after a scheduler restart that lost the
// assignment) reports the job once, stops retrying and asks the scheduler for new work. Retrying
// can never succeed, and while the worker retries it takes no other job.
func TestWorkerDropsJobUnknownToScheduler(t *testing.T) {
	limitCfg := overrides.Config{}
	limitCfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerCfg, schedulerClientCfg, overridesSvc, _, store := setupDependencies(ctx, t, limitCfg)
	workerCfg.FinishOnShutdownTimeout = 0

	compactionJob, err := nextFuncWithJob(store, tenant)(ctx, nil)
	require.NoError(t, err)
	require.NotEmpty(t, compactionJob.Detail.Compaction.Input)

	tests := []struct {
		name       string
		job        *tempopb.NextJobResponse
		wantStatus tempopb.JobStatus
	}{
		{
			name:       "compaction completes",
			job:        compactionJob,
			wantStatus: tempopb.JobStatus_JOB_STATUS_SUCCEEDED,
		},
		{
			name: "retention completes",
			job: &tempopb.NextJobResponse{
				JobId:  uuid.New().String(),
				Type:   tempopb.JobType_JOB_TYPE_RETENTION,
				Detail: tempopb.JobDetail{Tenant: tenant},
			},
			wantStatus: tempopb.JobStatus_JOB_STATUS_SUCCEEDED,
		},
		{
			name: "redaction completes",
			job: &tempopb.NextJobResponse{
				JobId: uuid.New().String(),
				Type:  tempopb.JobType_JOB_TYPE_REDACTION,
				Detail: tempopb.JobDetail{
					Tenant:    tenant,
					Redaction: &tempopb.RedactionDetail{BlockId: uuid.New().String()},
				},
			},
			wantStatus: tempopb.JobStatus_JOB_STATUS_SUCCEEDED,
		},
		{
			name: "job fails",
			job: &tempopb.NextJobResponse{
				JobId: uuid.New().String(),
				Type:  tempopb.JobType_JOB_TYPE_COMPACTION,
			},
			wantStatus: tempopb.JobStatus_JOB_STATUS_FAILED,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w, err := New(workerCfg, schedulerClientCfg, store, overridesSvc, prometheus.NewRegistry())
			require.NoError(t, err)

			var (
				mtx       sync.Mutex
				nextCalls int
				updates   []*tempopb.UpdateJobStatusRequest
			)
			w.backendScheduler = &mockScheduler{
				next: func(_ context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
					mtx.Lock()
					defer mtx.Unlock()
					nextCalls++
					if nextCalls == 1 {
						return tt.job, nil
					}
					return &tempopb.NextJobResponse{}, status.Error(codes.NotFound, "no jobs found")
				},
				updateJob: func(_ context.Context, req *tempopb.UpdateJobStatusRequest, _ ...grpc.CallOption) (*tempopb.UpdateJobStatusResponse, error) {
					mtx.Lock()
					defer mtx.Unlock()
					updates = append(updates, req)
					return &tempopb.UpdateJobStatusResponse{}, status.Error(codes.NotFound, "job not found")
				},
			}

			retriesBefore := testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues())
			droppedBefore := testutil.ToFloat64(metricWorkerJobsDropped)
			lastSuccessBefore := testutil.ToFloat64(metricWorkerLastSuccessfulJobTimestamp.WithLabelValues(tt.job.Type.String()))

			runCtx, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() { done <- w.running(runCtx) }()

			require.Eventually(t, func() bool {
				mtx.Lock()
				defer mtx.Unlock()
				return nextCalls >= 2
			}, 5*time.Second, 10*time.Millisecond, "the worker must ask for new work once the scheduler reports its job unknown")
			stop()
			require.NoError(t, <-done)

			mtx.Lock()
			defer mtx.Unlock()
			require.Len(t, updates, 1, "a job the scheduler does not know must be reported once, not retried")
			require.Equal(t, tt.job.JobId, updates[0].JobId)
			require.Equal(t, tt.wantStatus, updates[0].Status)
			require.Equal(t, retriesBefore, testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues()), "a call that is not retried must not count as a retry")
			require.Equal(t, droppedBefore+1, testutil.ToFloat64(metricWorkerJobsDropped), "a dropped job must be counted once")
			require.Equal(t, lastSuccessBefore, testutil.ToFloat64(metricWorkerLastSuccessfulJobTimestamp.WithLabelValues(tt.job.Type.String())), "a dropped job must not count as a success")
		})
	}
}

// TestWorkerRetriesJobReportOnTransientError verifies that a report the scheduler fails to take
// for any reason other than NotFound is sent again until the scheduler accepts it.
func TestWorkerRetriesJobReportOnTransientError(t *testing.T) {
	limitCfg := overrides.Config{}
	limitCfg.RegisterFlagsAndApplyDefaults(&flag.FlagSet{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	workerCfg, schedulerClientCfg, overridesSvc, _, store := setupDependencies(ctx, t, limitCfg)

	w, err := New(workerCfg, schedulerClientCfg, store, overridesSvc, prometheus.NewRegistry())
	require.NoError(t, err)

	job := &tempopb.NextJobResponse{
		JobId:  uuid.New().String(),
		Type:   tempopb.JobType_JOB_TYPE_RETENTION,
		Detail: tempopb.JobDetail{Tenant: tenant},
	}
	var reports []*tempopb.UpdateJobStatusRequest
	w.backendScheduler = &mockScheduler{
		next: func(_ context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
			return job, nil
		},
		updateJob: func(_ context.Context, req *tempopb.UpdateJobStatusRequest, _ ...grpc.CallOption) (*tempopb.UpdateJobStatusResponse, error) {
			reports = append(reports, req)
			if len(reports) == 1 {
				return &tempopb.UpdateJobStatusResponse{}, status.Error(codes.Unavailable, "error reading from server: connection reset by peer")
			}
			return &tempopb.UpdateJobStatusResponse{Success: true}, nil
		},
	}

	retriesBefore := testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues())
	droppedBefore := testutil.ToFloat64(metricWorkerJobsDropped)
	require.NoError(t, w.processJobs(ctx, ctx))

	require.Len(t, reports, 2, "a report that failed with Unavailable must be sent again")
	for _, r := range reports {
		require.Equal(t, job.JobId, r.JobId)
		require.Equal(t, tempopb.JobStatus_JOB_STATUS_SUCCEEDED, r.Status)
	}
	require.Equal(t, retriesBefore+1, testutil.ToFloat64(metricWorkerCallRetries.WithLabelValues()))
	require.Equal(t, droppedBefore, testutil.ToFloat64(metricWorkerJobsDropped), "a job the scheduler accepted must not count as dropped")
}

func TestIsSharded(t *testing.T) {
	tests := []struct {
		name     string
		store    string
		expected bool
	}{
		{
			name:     "empty store is not sharded",
			store:    "",
			expected: false,
		},
		{
			name:     "inmemory store is not sharded",
			store:    "inmemory",
			expected: false,
		},
		{
			name:     "memberlist store is sharded",
			store:    "memberlist",
			expected: true,
		},
		{
			name:     "consul store is sharded",
			store:    "consul",
			expected: true,
		},
		{
			name:     "etcd store is sharded",
			store:    "etcd",
			expected: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := &BackendWorker{
				cfg: Config{
					Ring: RingConfig{
						KVStore: kv.Config{
							Store: tc.store,
						},
					},
				},
			}
			assert.Equal(t, tc.expected, w.isSharded())
		})
	}
}

// An idle worker holds a long poll open. Stopping must end that poll right away rather than
// waiting for the scheduler to answer, and must not report the interrupted poll as a failure.
// The job context is deliberately left alive: it outlives the poll by FinishOnShutdownTimeout.
func TestProcessJobsStopsPollingWhenPollContextEnds(t *testing.T) {
	w := &BackendWorker{cfg: Config{Backoff: backoff.Config{MinBackoff: time.Millisecond, MaxBackoff: 2 * time.Millisecond}}}
	polling := make(chan struct{})
	w.backendScheduler = &mockScheduler{
		next: func(ctx context.Context, _ *tempopb.NextJobRequest, _ ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
			close(polling)
			<-ctx.Done() // a long poll: only the caller's context ends it
			return nil, ctx.Err()
		},
		updateJob: updateJobNoop,
	}

	pollCtx, stopPolling := context.WithCancel(context.Background())
	jobCtx := context.Background()

	done := make(chan error, 1)
	go func() { done <- w.processJobs(pollCtx, jobCtx) }()

	<-polling
	stopPolling()

	select {
	case err := <-done:
		require.NoError(t, err, "an interrupted poll is not a failure")
	case <-time.After(5 * time.Second):
		t.Fatal("processJobs kept polling after the poll context ended")
	}
}

// With the scheduler already gone, Next fails and the poll sits in its backoff. Stopping must end
// that too, and not surface as "backoff terminated: context canceled".
func TestProcessJobsStopsBackingOffWhenPollContextEnds(t *testing.T) {
	w := &BackendWorker{cfg: Config{Backoff: backoff.Config{MinBackoff: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond}}}
	failed := make(chan struct{}, 1)
	w.backendScheduler = &mockScheduler{
		next: func(context.Context, *tempopb.NextJobRequest, ...grpc.CallOption) (*tempopb.NextJobResponse, error) {
			select {
			case failed <- struct{}{}:
			default:
			}
			return nil, errors.New("connection refused")
		},
		updateJob: updateJobNoop,
	}

	pollCtx, stopPolling := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.processJobs(pollCtx, context.Background()) }()

	<-failed
	stopPolling()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("processJobs kept backing off after the poll context ended")
	}
}
