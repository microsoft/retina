// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.
package metrics

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cilium/cilium/api/v1/flow"
	"github.com/cilium/cilium/pkg/hubble/container"
	api "github.com/microsoft/retina/crd/api/v1alpha1"
	"github.com/microsoft/retina/pkg/common"
	"github.com/microsoft/retina/pkg/controllers/cache"
	"github.com/microsoft/retina/pkg/enricher"
	"github.com/microsoft/retina/pkg/exporter"
	"github.com/microsoft/retina/pkg/log"
	"github.com/microsoft/retina/pkg/managers/filtermanager"
	"github.com/microsoft/retina/pkg/pubsub"
	"github.com/microsoft/retina/pkg/utils"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	clocktesting "k8s.io/utils/clock/testing"
)

type cleanupRecordingMetric struct {
	AdvMetricsInterface
	calls chan string
}

func (m *cleanupRecordingMetric) DeletePodMetrics(namespace, podName string) int {
	m.calls <- namespace + "/" + podName
	return 1
}

func (m *cleanupRecordingMetric) Clean() {}

type blockingCleanupMetric struct {
	AdvMetricsInterface
	calls   chan string
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

type flowCountingCleanupMetric struct {
	AdvMetricsInterface
	mu           sync.Mutex
	flows        int
	deletedFlows chan int
}

func (m *flowCountingCleanupMetric) ProcessFlow(*flow.Flow) {
	m.mu.Lock()
	m.flows++
	m.mu.Unlock()
}

func (m *flowCountingCleanupMetric) DeletePodMetrics(string, string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.deletedFlows <- m.flows
	return 1
}

func (m *blockingCleanupMetric) DeletePodMetrics(namespace, podName string) int {
	m.calls <- namespace + "/" + podName
	m.once.Do(func() {
		close(m.started)
		<-m.release
	})
	return 1
}

type cleanupTestPubSub struct {
	mu        sync.Mutex
	callbacks []*pubsub.CallBackFunc
}

func (*cleanupTestPubSub) Publish(pubsub.PubSubTopic, interface{}) {}

func (p *cleanupTestPubSub) Subscribe(_ pubsub.PubSubTopic, callback *pubsub.CallBackFunc) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.callbacks = append(p.callbacks, callback)
	return "cleanup-test"
}

func (*cleanupTestPubSub) Unsubscribe(pubsub.PubSubTopic, string) error { return nil }

func (p *cleanupTestPubSub) callback(index int) *pubsub.CallBackFunc {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.callbacks[index]
}

func (p *cleanupTestPubSub) subscriptionCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.callbacks)
}

func newCleanupTestModule(t *testing.T, now time.Time) (*Module, *podMetricCleanupRun, *clocktesting.FakeClock, *cleanupRecordingMetric, context.CancelFunc) {
	t.Helper()
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	fakeClock := clocktesting.NewFakeClock(now)
	run := newPodMetricCleanupRun(ctx, fakeClock)
	metric := &cleanupRecordingMetric{calls: make(chan string, 10)}
	module := &Module{
		RWMutex: &sync.RWMutex{},
		l:       log.Logger().Named("MetricModule"),
		registry: map[string]AdvMetricsInterface{
			"recording": metric,
		},
	}
	module.wg.Add(1)
	go module.runPodMetricCleanup(run)

	return module, run, fakeClock, metric, func() {
		cancel()
		run.stop()
		module.wg.Wait()
	}
}

func waitForCleanupTimer(t *testing.T, fakeClock *clocktesting.FakeClock) {
	t.Helper()
	require.Eventually(t, func() bool {
		// The delaying queue always has a heartbeat waiter. A second waiter means
		// it has consumed the request and installed its deadline timer.
		return fakeClock.Waiters() > 1
	}, time.Second, time.Millisecond)
}

func requireNoCleanup(t *testing.T, metric *cleanupRecordingMetric) {
	t.Helper()
	select {
	case call := <-metric.calls:
		t.Fatalf("unexpected metric cleanup: %s", call)
	default:
	}
}

func requireCleanup(t *testing.T, metric *cleanupRecordingMetric, want string) {
	t.Helper()
	select {
	case got := <-metric.calls:
		require.Equal(t, want, got)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for metric cleanup %q", want)
	}
}

func TestPodMetricCleanupDelaysEachDeletionFromItsOwnEvent(t *testing.T) {
	module, run, fakeClock, metric, stop := newCleanupTestModule(t, time.Unix(1_000, 0))
	defer stop()

	firstEvent := cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("pod", "ns", nil))
	module.podCallBackFn(firstEvent, run)
	// Replacing the event object after the callback verifies the queued request
	// owns its namespace/name instead of retaining the mutable event payload.
	firstEvent.Obj = common.NewRetinaEndpoint("replacement", "other", nil)
	waitForCleanupTimer(t, fakeClock)

	fakeClock.Step(30 * time.Second)
	module.podCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("pod", "ns", nil)), run)
	requireNoCleanup(t, metric)

	fakeClock.Step(30 * time.Second)
	requireCleanup(t, metric, "ns/pod")
	requireNoCleanup(t, metric)

	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(30 * time.Second)
	requireCleanup(t, metric, "ns/pod")
}

func TestPodMetricCleanupMissingIPStillQueuesWhileFilterWorkRemainsImmediate(t *testing.T) {
	module, run, fakeClock, metric, stop := newCleanupTestModule(t, time.Unix(2_000, 0))
	defer stop()

	module.podCallBackFn(
		cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("pod", "ns", nil)),
		run,
	)
	requireNoCleanup(t, metric)
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(podMetricCleanupDelay)
	requireCleanup(t, metric, "ns/pod")
}

func TestPodMetricCleanupDelaysLocalAndRemoteCollectorsPastLateFlow(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fakeClock := clocktesting.NewFakeClock(time.Unix(2_500, 0))
	run := newPodMetricCleanupRun(ctx, fakeClock)
	local := &flowCountingCleanupMetric{deletedFlows: make(chan int, 1)}
	remote := &flowCountingCleanupMetric{deletedFlows: make(chan int, 1)}
	module := &Module{
		RWMutex: &sync.RWMutex{},
		l:       log.Logger().Named("MetricModule"),
		registry: map[string]AdvMetricsInterface{
			"local":  local,
			"remote": remote,
		},
	}
	module.wg.Add(1)
	go module.runPodMetricCleanup(run)
	defer func() {
		cancel()
		run.stop()
		module.wg.Wait()
	}()

	run.add("ns", "pod")
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(podMetricCleanupDelay - time.Second)
	require.Empty(t, local.deletedFlows)
	require.Empty(t, remote.deletedFlows)

	local.ProcessFlow(&flow.Flow{})
	remote.ProcessFlow(&flow.Flow{})
	fakeClock.Step(time.Second)
	select {
	case got := <-local.deletedFlows:
		require.Equal(t, 1, got)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for local cleanup")
	}
	select {
	case got := <-remote.deletedFlows:
		require.Equal(t, 1, got)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for remote cleanup")
	}
}

func TestPodMetricCleanupShutdownDiscardsReadyAndDelayedBacklog(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	fakeClock := clocktesting.NewFakeClock(time.Unix(3_000, 0))
	run := newPodMetricCleanupRun(ctx, fakeClock)
	metric := &blockingCleanupMetric{
		calls:   make(chan string, 3),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	module := &Module{
		RWMutex: &sync.RWMutex{},
		l:       log.Logger().Named("MetricModule"),
		registry: map[string]AdvMetricsInterface{
			"blocking": metric,
		},
	}
	module.wg.Add(1)
	go module.runPodMetricCleanup(run)

	run.add("ns", "ready-one")
	run.add("ns", "ready-two")
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(30 * time.Second)
	run.add("ns", "delayed")
	fakeClock.Step(30 * time.Second)
	select {
	case <-metric.started:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for in-flight cleanup")
	}

	cancel()
	run.stop()
	close(metric.release)
	module.wg.Wait()
	fakeClock.Step(2 * podMetricCleanupDelay)
	require.Len(t, metric.calls, 1)
}

func TestPodMetricCleanupReconcileRetainsOnlyForExistingCollectors(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	mockEnricher := enricher.NewMockEnricherInterface(ctrl)
	mockFilter := filtermanager.NewMockIFilterManager(ctrl)
	mockCache := cache.NewMockCacheInterface(ctrl)
	mockEnricher.EXPECT().ExportReader().DoAndReturn(func() *container.RingReader {
		return container.NewRingReader(container.NewRing(container.Capacity1), 0)
	}).AnyTimes()
	mockCache.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	mockFilter.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockFilter.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	fakeClock := clocktesting.NewFakeClock(time.Unix(5_000, 0))
	testPubSub := &cleanupTestPubSub{}
	module := &Module{
		RWMutex:               &sync.RWMutex{},
		l:                     log.Logger().Named("MetricModule"),
		moduleCtx:             context.Background(),
		pubsub:                testPubSub,
		enricher:              mockEnricher,
		filterManager:         mockFilter,
		daemonCache:           mockCache,
		dirtyPods:             common.NewDirtyCache(),
		registry:              make(map[string]AdvMetricsInterface),
		podMetricCleanupClock: fakeClock,
	}

	initial := &api.MetricsSpec{}
	require.NoError(t, module.Reconcile(initial))

	metric := &cleanupRecordingMetric{calls: make(chan string, 10)}
	module.Lock()
	module.registry["recording"] = metric
	module.Unlock()

	oldCallback := testPubSub.callback(0)
	(*oldCallback)(cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("kept", "ns", nil)))
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(45 * time.Second)

	namespaceOnly := &api.MetricsSpec{}
	namespaceOnly.Namespaces.Include = []string{"included"}
	require.NoError(t, module.Reconcile(namespaceOnly))
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(15 * time.Second)
	requireCleanup(t, metric, "ns/kept")

	currentCallback := testPubSub.callback(0)
	(*currentCallback)(cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("discarded", "ns", nil)))
	waitForCleanupTimer(t, fakeClock)

	replaced := &api.MetricsSpec{
		ContextOptions: []api.MetricsContextOptions{{MetricName: "not-a-metric"}},
	}
	replaced.Namespaces.Include = []string{"included"}
	require.NoError(t, module.Reconcile(replaced))
	fakeClock.Step(2 * podMetricCleanupDelay)
	requireNoCleanup(t, metric)

	module.ctxCancel()
	module.wg.Wait()
}

func TestMetricsNamespaceReconcileUpdatesFiltersWithoutRestart(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	useIsolatedAdvancedRegistry(t)

	ctrl := gomock.NewController(t)
	mockEnricher := enricher.NewMockEnricherInterface(ctrl)
	mockFilter := filtermanager.NewMockIFilterManager(ctrl)
	mockCache := cache.NewMockCacheInterface(ctrl)
	mockEnricher.EXPECT().ExportReader().DoAndReturn(func() *container.RingReader {
		return container.NewRingReader(container.NewRing(container.Capacity1), 0)
	}).AnyTimes()

	firstIP := net.IPv4(10, 0, 0, 1)
	secondIP := net.IPv4(10, 0, 0, 2)
	mockCache.EXPECT().GetIPsByNamespace("first").Return([]net.IP{firstIP}).Times(2)
	mockCache.EXPECT().GetIPsByNamespace("second").Return([]net.IP{secondIP}).Times(1)
	mockFilter.EXPECT().AddIPs([]net.IP{firstIP}, metricModuleReq, moduleReqMetadata).Return(nil)
	mockFilter.EXPECT().AddIPs([]net.IP{secondIP}, metricModuleReq, moduleReqMetadata).Return(nil)
	mockFilter.EXPECT().DeleteIPs([]net.IP{firstIP}, metricModuleReq, moduleReqMetadata).Return(nil)

	testPubSub := &cleanupTestPubSub{}
	module := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		moduleCtx:     context.Background(),
		pubsub:        testPubSub,
		enricher:      mockEnricher,
		filterManager: mockFilter,
		daemonCache:   mockCache,
		dirtyPods:     common.NewDirtyCache(),
		registry:      make(map[string]AdvMetricsInterface),
	}
	options := []api.MetricsContextOptions{{
		MetricName:   utils.ForwardPacketsGaugeName,
		SourceLabels: []string{namespaceCtxOption, podCtxOption},
	}}
	initial := &api.MetricsSpec{
		ContextOptions: options,
		Namespaces:     api.MetricsNamespaces{Include: []string{"first"}},
	}
	require.NoError(t, module.Reconcile(initial))
	t.Cleanup(func() {
		module.ctxCancel()
		module.wg.Wait()
	})

	initialCleanup := module.podMetricCleanup
	require.Equal(t, 1, testPubSub.subscriptionCount())

	updated := &api.MetricsSpec{
		ContextOptions: options,
		Namespaces:     api.MetricsNamespaces{Include: []string{"second"}},
	}
	require.NoError(t, module.Reconcile(updated))

	require.Same(t, initialCleanup, module.podMetricCleanup)
	require.Equal(t, 1, testPubSub.subscriptionCount())
	require.Same(t, updated, module.currentSpec)
}

func TestPodMetricCleanupDispatchedDeleteSurvivesRetainedCollectorReconcile(t *testing.T) {
	const (
		regressionNamespace = "retained-cleanup"
		unknownContextValue = "unknown"
	)

	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	useIsolatedAdvancedRegistry(t)

	ctrl := gomock.NewController(t)
	mockEnricher := enricher.NewMockEnricherInterface(ctrl)
	mockFilter := filtermanager.NewMockIFilterManager(ctrl)
	mockCache := cache.NewMockCacheInterface(ctrl)
	mockEnricher.EXPECT().ExportReader().DoAndReturn(func() *container.RingReader {
		return container.NewRingReader(container.NewRing(container.Capacity1), 0)
	}).AnyTimes()
	mockCache.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	mockFilter.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	mockFilter.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	fakeClock := clocktesting.NewFakeClock(time.Unix(6_000, 0))
	testPubSub := &cleanupTestPubSub{}
	module := &Module{
		RWMutex:               &sync.RWMutex{},
		l:                     log.Logger().Named("MetricModule"),
		moduleCtx:             context.Background(),
		pubsub:                testPubSub,
		enricher:              mockEnricher,
		filterManager:         mockFilter,
		daemonCache:           mockCache,
		dirtyPods:             common.NewDirtyCache(),
		registry:              make(map[string]AdvMetricsInterface),
		podMetricCleanupClock: fakeClock,
	}

	initial := &api.MetricsSpec{
		ContextOptions: []api.MetricsContextOptions{{
			MetricName:   utils.ForwardPacketsGaugeName,
			SourceLabels: []string{namespaceCtxOption, podCtxOption},
		}},
	}
	require.NoError(t, module.Reconcile(initial))
	t.Cleanup(func() {
		module.ctxCancel()
		module.wg.Wait()
	})

	initialCleanup := module.podMetricCleanup
	metric := module.registry[utils.ForwardPacketsGaugeName]
	require.NotNil(t, metric)
	metric.ProcessFlow(podMetricTestFlow(
		flow.Verdict_FORWARDED,
		regressionNamespace,
		podMetricTestPodName,
		"remote-peer",
		"peer-pod",
	))
	const currentPod = "current-pod"
	metric.ProcessFlow(podMetricTestFlow(
		flow.Verdict_FORWARDED,
		regressionNamespace,
		currentPod,
		"",
		"",
	))
	victimLabels := prometheus.Labels{
		sourceCtxPrefix + namespaceCtxOption: regressionNamespace,
		sourceCtxPrefix + podCtxOption:       podMetricTestPodName,
	}
	currentLabels := prometheus.Labels{
		sourceCtxPrefix + namespaceCtxOption: regressionNamespace,
		sourceCtxPrefix + podCtxOption:       currentPod,
	}
	_, found := gatheredMetricValue(t, exporter.AdvancedRegistry, victimLabels)
	require.True(t, found)
	_, found = gatheredMetricValue(t, exporter.AdvancedRegistry, currentLabels)
	require.True(t, found)

	dispatchedOldCallback := testPubSub.callback(0)
	namespaceOnly := &api.MetricsSpec{ContextOptions: initial.ContextOptions}
	namespaceOnly.Namespaces.Include = []string{regressionNamespace, "first-retained-scope"}
	require.NoError(t, module.Reconcile(namespaceOnly))
	require.Same(t, metric, module.registry[utils.ForwardPacketsGaugeName])
	require.Same(t, initialCleanup, module.podMetricCleanup)
	namespaceOnlyAgain := &api.MetricsSpec{ContextOptions: initial.ContextOptions}
	namespaceOnlyAgain.Namespaces.Include = []string{regressionNamespace, "second-retained-scope"}
	require.NoError(t, module.Reconcile(namespaceOnlyAgain))
	require.Same(t, metric, module.registry[utils.ForwardPacketsGaugeName])
	require.Same(t, initialCleanup, module.podMetricCleanup)

	(*dispatchedOldCallback)(cache.NewCacheEvent(
		cache.EventTypePodDeleted,
		common.NewRetinaEndpoint(podMetricTestPodName, regressionNamespace, nil),
	))
	currentCallback := testPubSub.callback(0)
	(*currentCallback)(cache.NewCacheEvent(
		cache.EventTypePodDeleted,
		common.NewRetinaEndpoint(currentPod, regressionNamespace, nil),
	))
	fakeClock.Step(2 * podMetricCleanupDelay)

	require.Eventually(t, func() bool {
		_, found = gatheredMetricValue(t, exporter.AdvancedRegistry, victimLabels)
		_, currentFound := gatheredMetricValue(t, exporter.AdvancedRegistry, currentLabels)
		return !found && !currentFound
	}, time.Second, time.Millisecond)

	staleReplacementCallback := currentCallback
	replacement := &api.MetricsSpec{
		ContextOptions: []api.MetricsContextOptions{{
			MetricName:   utils.ForwardPacketsGaugeName,
			SourceLabels: []string{ipCtxOption, namespaceCtxOption, podCtxOption},
		}},
		Namespaces: namespaceOnlyAgain.Namespaces,
	}
	require.NoError(t, module.Reconcile(replacement))
	replacementMetric := module.registry[utils.ForwardPacketsGaugeName]
	require.NotSame(t, metric, replacementMetric)
	replacementMetric.ProcessFlow(podMetricTestFlow(
		flow.Verdict_FORWARDED,
		regressionNamespace,
		podMetricTestPodName,
		"",
		"",
	))
	const replacementControlPod = "replacement-control"
	replacementMetric.ProcessFlow(podMetricTestFlow(
		flow.Verdict_FORWARDED,
		regressionNamespace,
		replacementControlPod,
		"",
		"",
	))
	replacementLabels := prometheus.Labels{
		sourceCtxPrefix + ipCtxOption:        unknownContextValue,
		sourceCtxPrefix + namespaceCtxOption: regressionNamespace,
		sourceCtxPrefix + podCtxOption:       podMetricTestPodName,
	}
	replacementControlLabels := prometheus.Labels{
		sourceCtxPrefix + ipCtxOption:        unknownContextValue,
		sourceCtxPrefix + namespaceCtxOption: regressionNamespace,
		sourceCtxPrefix + podCtxOption:       replacementControlPod,
	}
	_, found = gatheredMetricValue(t, exporter.AdvancedRegistry, replacementLabels)
	require.True(t, found)
	_, found = gatheredMetricValue(t, exporter.AdvancedRegistry, replacementControlLabels)
	require.True(t, found)

	(*staleReplacementCallback)(cache.NewCacheEvent(
		cache.EventTypePodDeleted,
		common.NewRetinaEndpoint(podMetricTestPodName, regressionNamespace, nil),
	))
	fakeClock.Step(time.Second)
	currentReplacementCallback := testPubSub.callback(1)
	(*currentReplacementCallback)(cache.NewCacheEvent(
		cache.EventTypePodDeleted,
		common.NewRetinaEndpoint(replacementControlPod, regressionNamespace, nil),
	))
	waitForCleanupTimer(t, fakeClock)
	fakeClock.Step(2 * podMetricCleanupDelay)
	require.Eventually(t, func() bool {
		_, controlFound := gatheredMetricValue(t, exporter.AdvancedRegistry, replacementControlLabels)
		return !controlFound
	}, time.Second, time.Millisecond)
	_, found = gatheredMetricValue(t, exporter.AdvancedRegistry, replacementLabels)
	require.True(t, found, "callback for replaced collectors must not delete replacement series")
}
