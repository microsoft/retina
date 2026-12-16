// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.
package metrics

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/cilium/cilium/api/v1/flow"
	api "github.com/microsoft/retina/crd/api/v1alpha1"
	"github.com/microsoft/retina/crd/api/v1alpha1/validations"
	"github.com/microsoft/retina/pkg/common"
	kcfg "github.com/microsoft/retina/pkg/config"
	"github.com/microsoft/retina/pkg/controllers/cache"
	"github.com/microsoft/retina/pkg/enricher"
	"github.com/microsoft/retina/pkg/exporter"
	"github.com/microsoft/retina/pkg/log"
	"github.com/microsoft/retina/pkg/managers/filtermanager"
	"github.com/microsoft/retina/pkg/metrics"
	"github.com/microsoft/retina/pkg/pubsub"
	"github.com/microsoft/retina/pkg/utils"
	"go.uber.org/zap"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
)

const (
	forward       string = "forward"
	drop          string = "drop"
	tcp           string = "tcp"
	nodeApiserver string = "node_apiserver"
	dns           string = "dns"
	pktmon        string = "pktmon"

	metricModuleReq filtermanager.Requestor = "metricModule"
	interval        time.Duration           = 1 * time.Second

	podMetricCleanupDelay = time.Minute
)

var (
	m    *Module
	once sync.Once
	// moduleReqMetadata is the metadata for the metric module. This metadata is used for namespaces
	moduleReqMetadata filtermanager.RequestMetadata = filtermanager.RequestMetadata{
		RuleID: "namespace",
	}
	// modulePodReqMetadata is the metadata for the metric module pods.
	// and the ips can be removed separately. Removing a namespace should remove pod ips in that namespace, but if the pod
	// was added to the filtermanager separately, then the pod ip should still exist in the filtermap since it has another reference.
	modulePodReqMetadata filtermanager.RequestMetadata = filtermanager.RequestMetadata{
		RuleID: "pod",
	}
)

type Module struct {
	*sync.RWMutex
	// ctx is the parent context
	ctx context.Context

	ctxCancel context.CancelFunc

	// moduleCtx is the context of the metric module
	moduleCtx context.Context

	// l is the logger
	l *log.ZapLogger

	// daemon config
	daemonConfig *kcfg.Config

	// metricConfigs is the list of metric configurations from CRD
	configs []*api.MetricsConfiguration

	// current metrics spec for metrics module
	currentSpec *api.MetricsSpec

	// pubsub is the pubsub client
	pubsub pubsub.PubSubInterface

	// isRunning is the flag to indicate if the metric module is running
	isRunning bool

	// enricher to read events from
	enricher enricher.EnricherInterface

	// wg is the wait group for the metric module
	wg sync.WaitGroup

	// includedNamespaces for metrics
	includedNamespaces map[string]struct{}

	// excludedNamespaces for metrics
	excludedNamespaces map[string]struct{}

	// metrics registry
	registry map[string]AdvMetricsInterface

	// filterManager to add or delete ip address filters
	filterManager filtermanager.IFilterManager

	// cache is the cache of all the objects
	daemonCache cache.CacheInterface

	// dirtyPods is the map of pod IPs to add or delete
	// from filtermanager
	// todo need metadata , not just net.ip (need new struct)
	dirtyPods *common.DirtyCache

	// pubsub subscription uuid
	pubsubPodSub string

	// podMetricCleanup is the queue owned by the current run. Pubsub callbacks
	// capture their run directly instead of consulting this field.
	podMetricCleanup *podMetricCleanupRun

	// podMetricCleanupClock is overridden only by tests.
	podMetricCleanupClock clock.WithTicker
}

type podMetricCleanupRequest struct {
	namespace string
	podName   string
	deadline  time.Time
}

type podMetricCleanupRun struct {
	ctx   context.Context
	clock clock.WithTicker
	queue workqueue.TypedDelayingInterface[*podMetricCleanupRequest]

	mu        sync.Mutex
	accepting bool
}

func newPodMetricCleanupRun(ctx context.Context, queueClock clock.WithTicker) *podMetricCleanupRun {
	if queueClock == nil {
		queueClock = clock.RealClock{}
	}
	return &podMetricCleanupRun{
		ctx:       ctx,
		clock:     queueClock,
		queue:     workqueue.NewTypedDelayingQueueWithConfig(workqueue.TypedDelayingQueueConfig[*podMetricCleanupRequest]{Clock: queueClock}),
		accepting: true,
	}
}

func (r *podMetricCleanupRun) add(namespace, podName string) {
	request := &podMetricCleanupRequest{
		namespace: namespace,
		podName:   podName,
		deadline:  r.clock.Now().Add(podMetricCleanupDelay),
	}
	r.addRequest(request)
}

func (r *podMetricCleanupRun) addRequest(request *podMetricCleanupRequest) {
	r.mu.Lock()
	if !r.accepting || r.ctx.Err() != nil {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	r.queue.AddAfter(request, request.deadline.Sub(r.clock.Now()))
}

func (r *podMetricCleanupRun) begin() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accepting && r.ctx.Err() == nil
}

func (r *podMetricCleanupRun) stop() {
	r.mu.Lock()
	r.accepting = false
	r.mu.Unlock()
	r.queue.ShutDown()
}

func InitModule(ctx context.Context,
	conf *kcfg.Config,
	pubsub pubsub.PubSubInterface,
	enricher enricher.EnricherInterface,
	fm filtermanager.IFilterManager,
	cache cache.CacheInterface,
) *Module {
	// this is a thread-safe singleton instance of the metric module
	once.Do(func() {
		m = &Module{
			RWMutex:       &sync.RWMutex{},
			l:             log.Logger().Named(string("MetricModule")),
			pubsub:        pubsub,
			configs:       make([]*api.MetricsConfiguration, 0),
			enricher:      enricher,
			wg:            sync.WaitGroup{},
			registry:      make(map[string]AdvMetricsInterface),
			moduleCtx:     ctx,
			filterManager: fm,
			daemonCache:   cache,
			dirtyPods:     common.NewDirtyCache(),
			pubsubPodSub:  "",
			daemonConfig:  conf,
		}
	})

	return m
}

func (m *Module) Reconcile(spec *api.MetricsSpec) error {
	// If the new spec has not changed, then do nothing.
	if m.currentSpec != nil && m.currentSpec.Equals(spec) {
		m.l.Debug("Spec has not changed. Not reconciling.")
		return nil
	}

	retainCollectors := m.currentSpec != nil &&
		validations.MetricsContextOptionsCompare(m.currentSpec.ContextOptions, spec.ContextOptions)

	if retainCollectors {
		m.l.Info("Reconciling metric module namespaces", zap.Any("namespaces", spec.Namespaces))
		m.Lock()
		defer m.Unlock()
		m.updateNamespaceLists(spec)
		m.currentSpec = spec
		return nil
	}

	if m.ctxCancel != nil {
		m.l.Warn("Metric module is running. Cannot reconcile.")
		// need to cancel the current context and create a new one

		m.ctxCancel()
		m.wg.Wait()
	}

	m.l.Info("Reconciling metric module", zap.Any("spec", spec))

	m.Lock()
	defer m.Unlock()

	m.updateNamespaceLists(spec)

	m.updateMetricsContexts(spec)

	m.currentSpec = spec

	newCtx, cancel := context.WithCancel(m.moduleCtx)
	m.ctxCancel = cancel
	m.ctx = newCtx
	m.run(newCtx)
	return nil
}

func (m *Module) updateNamespaceLists(spec *api.MetricsSpec) {
	if len(spec.Namespaces.Include) > 0 && len(spec.Namespaces.Exclude) > 0 {
		m.l.Error("Both included and excluded namespaces are specified. Cannot reconcile.")
		return
	}

	if len(spec.Namespaces.Include) > 0 {
		m.l.Info("Including namespaces", zap.Strings("namespaces", spec.Namespaces.Include))
		m.appendExcludeList([]string{})
		m.appendIncludeList(spec.Namespaces.Include)
	} else if len(spec.Namespaces.Exclude) > 0 {
		m.l.Info("Excluding namespaces", zap.Strings("namespaces", spec.Namespaces.Exclude))
		m.appendIncludeList([]string{})
		m.appendExcludeList(spec.Namespaces.Exclude)
	} else {
		m.appendIncludeList([]string{})
		m.appendExcludeList([]string{})
	}
}

func (m *Module) updateMetricsContexts(spec *api.MetricsSpec) {
	// clean old metrics from registry (remove prometheus collectors and remove map entry)
	// reset the advanced metrics registry
	for key, metricObj := range m.registry {
		metricObj.Clean()
		delete(m.registry, key)
	}

	exporter.ResetAdvancedMetricsRegistry()

	ctxType := remoteContext
	if m.daemonConfig != nil && !m.daemonConfig.RemoteContext {
		// when localcontext is enabled, we do not need the context options for both src and dst
		// metrics aggregation will be on a single pod basis and not the src/dst pod combination basis.
		// so we can getaway with just one context type. For this reason we will only use srccontext
		ctxType = localContext
	}

	for _, ctxOption := range spec.ContextOptions {
		var ttl time.Duration
		var err error
		if ctxOption.TTL != "" {
			ttl, err = time.ParseDuration(ctxOption.TTL)
			// this shouldn't happen since we've already validated the CRD, but put some safety here just in case
			if err != nil {
				m.l.Error("Invalid TTL format", zap.String("metricName", ctxOption.MetricName), zap.Error(err))
				continue
			}
		}
		switch {
		case strings.Contains(ctxOption.MetricName, forward):
			fm := NewForwardCountMetrics(&ctxOption, m.l, ctxType, ttl)
			if fm != nil {
				m.registry[ctxOption.MetricName] = fm
			}
		case strings.Contains(ctxOption.MetricName, drop):
			dm := NewDropCountMetrics(&ctxOption, m.l, ctxType, ttl)
			if dm != nil {
				m.registry[ctxOption.MetricName] = dm
			}
		case strings.Contains(ctxOption.MetricName, tcp):
			tm := NewTCPMetrics(&ctxOption, m.l, ctxType, ttl)
			if tm != nil {
				m.registry[ctxOption.MetricName] = tm
			}
			tr := NewTCPRetransMetrics(&ctxOption, m.l, ctxType, ttl)
			if tr != nil {
				m.registry[ctxOption.MetricName] = tr
			}
		case strings.Contains(ctxOption.MetricName, nodeApiserver):
			// Uses the pattern we will follow in future where each base metric has one instance.
			// Example - tcp, latency, dns, etc.
			lm := NewLatencyMetrics(&ctxOption, m.l, ctxType)
			if lm != nil {
				m.registry[nodeApiserver] = lm
			}
		case strings.Contains(ctxOption.MetricName, dns) || strings.Contains(ctxOption.MetricName, pktmon):
			dm := NewDNSMetrics(&ctxOption, m.l, ctxType, ttl)
			if dm != nil {
				m.registry[ctxOption.MetricName] = dm
			}
		default:
			m.l.Error("Invalid metric name", zap.String("metricName", ctxOption.MetricName))
		}
	}

	for metricName, metricObj := range m.registry {
		metricObj.Init(metricName)
	}
}

func (m *Module) run(newCtx context.Context) {
	if m.isRunning {
		m.l.Warn("Metric module is already running. Cannot start again.")
		return
	}

	cleanup := newPodMetricCleanupRun(newCtx, m.podMetricCleanupClock)
	m.podMetricCleanup = cleanup

	cbFunc := pubsub.CallBackFunc(func(obj interface{}) {
		m.podCallBackFn(obj, cleanup)
	})
	subscriptionID := m.pubsub.Subscribe(common.PubSubPods, &cbFunc)
	m.pubsubPodSub = subscriptionID

	m.wg.Add(1)
	go m.runPodMetricCleanup(cleanup)

	m.wg.Add(1)
	go func() {
		m.Lock()
		m.isRunning = true
		m.ctx = newCtx
		m.Unlock()

		evReader := m.enricher.ExportReader()
		for {
			ev := evReader.NextFollow(newCtx)
			if ev == nil {
				break
			}

			switch ev.Event.(type) {
			case *flow.Flow:
				m.RLock()
				f := ev.Event.(*flow.Flow)
				m.l.Debug("converted flow object", zap.Any("flow l4", f.IP))
				for _, metricObj := range m.registry {
					metricObj.ProcessFlow(f)
				}
				m.RUnlock()
			case *flow.LostEvent:
				ev := ev.Event.(*flow.LostEvent)
				// the number of lost events == the size of the ring buffer initialized.
				metrics.LostEventsCounter.WithLabelValues(utils.EnricherRing, string(metricModuleReq)).Add(float64(ev.NumEventsLost))
			default:
				m.l.Warn("Unknown event type", zap.Any("event", ev))
			}
		}

		err := evReader.Close()
		if err != nil {
			m.l.Error("Error closing the event reader", zap.Error(err))
		}
		m.Lock()
		m.isRunning = false
		m.ctx = nil
		m.Unlock()

		m.wg.Done()
	}()

	m.wg.Add(1)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.l.Debug("Processing dirty pods")
				m.applyDirtyPods()
			case <-newCtx.Done():
				m.l.Info("Context cancelled. Exiting.")
				cleanup.stop()
				err := m.pubsub.Unsubscribe(common.PubSubPods, subscriptionID)
				if err != nil {
					m.l.Error("Error unsubscribing from pubsub", zap.Error(err))
				}
				m.wg.Done()
				return
			}
		}
	}()
}

func (m *Module) runPodMetricCleanup(run *podMetricCleanupRun) {
	defer m.wg.Done()
	for {
		request, shutdown := run.queue.Get()
		if shutdown {
			return
		}

		// ShutDown intentionally leaves ready items available from Get. Gate
		// every scan on this run's state so teardown cannot drain that backlog.
		if !run.begin() {
			run.queue.Done(request)
			return
		}

		m.RLock()
		var deleted int
		for _, metricObj := range m.registry {
			deleted += metricObj.DeletePodMetrics(request.namespace, request.podName)
		}
		m.RUnlock()
		run.queue.Done(request)

		m.l.Debug("Finished pod metric cleanup",
			zap.String("namespace", request.namespace),
			zap.String("pod", request.podName),
			zap.Int("deleted", deleted))
	}
}

func (m *Module) appendIncludeList(namespaces []string) {
	if m.includedNamespaces == nil {
		m.includedNamespaces = make(map[string]struct{})
	}

	m.l.Info("Appending namespaces to include list", zap.Strings("namespaces", namespaces))

	// TODO here we will need to check for IP which
	// needs to be added to filter manager and which needs to be removed
	// this logic is for temporary testing purposes. We will need to support multiple scenarios
	// 1. Adding Ips initially when CRD is added
	// 2. adding or deleting IPs when pods get created or deleted in namespace of interest
	// 3. adding or deleting IPs when namespace is added or deleted
	// 4. deleting ips when CRD is deleted

	tempNewNs := make(map[string]struct{})
	for _, ns := range namespaces {
		tempNewNs[ns] = struct{}{}
	}

	m.l.Info("Current included namespaces", zap.Any("namespaces", m.includedNamespaces))
	toAdd, toRemove := make([]string, 0), make([]string, 0)
	for _, ns := range namespaces {
		if _, ok := m.includedNamespaces[ns]; !ok {
			toAdd = append(toAdd, ns)
		}
	}

	for ns := range m.includedNamespaces {
		if _, ok := tempNewNs[ns]; !ok {
			toRemove = append(toRemove, ns)
			delete(m.includedNamespaces, ns)
		}
	}

	if len(m.includedNamespaces) != len(tempNewNs) {
		m.includedNamespaces = tempNewNs
	}

	m.l.Info("Namespaces to add", zap.Strings("namespaces", toAdd))
	m.l.Info("Namespaces to remove", zap.Strings("namespaces", toRemove))

	// toAdd namespace IPs to filter manager
	for _, ns := range toAdd {
		ips := m.daemonCache.GetIPsByNamespace(ns)
		m.l.Info("Adding IPs to filter manager", zap.String("namespace", ns), zap.String("ips", fmt.Sprint(ips)))

		err := m.filterManager.AddIPs(ips, metricModuleReq, moduleReqMetadata)
		if err != nil {
			m.l.Error("Error adding IPs to filter manager", zap.Error(err))
		}
	}

	// toRemove namespace IPs from filter manager
	for _, ns := range toRemove {
		ips := m.daemonCache.GetIPsByNamespace(ns)
		m.l.Info("Removing IPs from filter manager", zap.String("namespace", ns), zap.String("ips", fmt.Sprint(ips)))

		err := m.filterManager.DeleteIPs(ips, metricModuleReq, moduleReqMetadata)
		if err != nil {
			m.l.Error("Error removing IPs from filter manager", zap.Error(err))
		}
	}
}

func (m *Module) appendExcludeList(ns []string) {
	if m.excludedNamespaces == nil {
		m.excludedNamespaces = make(map[string]struct{})
	}

	m.l.Info("Appending namespaces to exclude list", zap.Strings("namespaces", ns))

	tempNewNs := make(map[string]struct{})
	for _, n := range ns {
		tempNewNs[n] = struct{}{}
	}

	m.l.Info("Current excluded namespaces", zap.Any("namespaces", m.excludedNamespaces))
	newlyExcluded, newlyUnexcluded := make([]string, 0), make([]string, 0)

	// Namespaces that are in the new list but not in the old list
	for _, n := range ns {
		if _, ok := m.excludedNamespaces[n]; !ok {
			newlyExcluded = append(newlyExcluded, n)
		}
	}

	// Namespaces that were in the old list but not in the new list
	for n := range m.excludedNamespaces {
		if _, ok := tempNewNs[n]; !ok {
			newlyUnexcluded = append(newlyUnexcluded, n)
		}
	}

	m.excludedNamespaces = tempNewNs

	m.l.Info("Namespaces newly excluded", zap.Strings("namespaces", newlyExcluded))
	m.l.Info("Namespaces newly un-excluded", zap.Strings("namespaces", newlyUnexcluded))

	// For newly excluded namespaces: remove their IPs from filtermanager
	for _, n := range newlyExcluded {
		ips := m.daemonCache.GetIPsByNamespace(n)
		m.l.Info("Removing IPs from filter manager (excluded)", zap.String("namespace", n), zap.Any("ips", ips))

		err := m.filterManager.DeleteIPs(ips, metricModuleReq, moduleReqMetadata)
		if err != nil {
			m.l.Error("Error removing IPs from filter manager", zap.Error(err))
		}
	}

	// For newly un-excluded namespaces: add their IPs to filtermanager
	for _, n := range newlyUnexcluded {
		ips := m.daemonCache.GetIPsByNamespace(n)
		m.l.Info("Adding IPs to filter manager (un-excluded)", zap.String("namespace", n), zap.Any("ips", ips))

		err := m.filterManager.AddIPs(ips, metricModuleReq, moduleReqMetadata)
		if err != nil {
			m.l.Error("Error adding IPs to filter manager", zap.Error(err))
		}
	}

	// When transitioning to exclude mode, add IPs for all non-excluded namespaces
	if len(newlyExcluded) > 0 && len(newlyUnexcluded) == 0 && len(newlyExcluded) == len(ns) {
		allNs := m.daemonCache.GetAllNamespaces()
		for _, n := range allNs {
			if _, excluded := m.excludedNamespaces[n]; !excluded {
				ips := m.daemonCache.GetIPsByNamespace(n)
				m.l.Info("Adding IPs to filter manager (non-excluded)", zap.String("namespace", n), zap.Any("ips", ips))

				err := m.filterManager.AddIPs(ips, metricModuleReq, moduleReqMetadata)
				if err != nil {
					m.l.Error("Error adding IPs to filter manager", zap.Error(err))
				}
			}
		}
	}
}

func (m *Module) PodCallBackFn(obj interface{}) {
	m.RLock()
	cleanup := m.podMetricCleanup
	m.RUnlock()
	m.podCallBackFn(obj, cleanup)
}

func (m *Module) podCallBackFn(obj interface{}, cleanup *podMetricCleanupRun) {
	event := obj.(*cache.CacheEvent)
	if event == nil {
		return
	}

	pod := event.Obj.(*common.RetinaEndpoint)
	if pod == nil {
		return
	}

	if event.Type == cache.EventTypePodDeleted {
		namespace, podName := pod.Namespace(), pod.Name()
		if namespace == "" || podName == "" {
			m.l.Debug("Skipping pod metric cleanup for incomplete identity",
				zap.String("namespace", namespace),
				zap.String("pod", podName))
		} else if cleanup != nil {
			cleanup.add(namespace, podName)
		}
	}

	ip, err := pod.PrimaryNetIP()
	if err != nil || ip == nil {
		m.l.Error("Error getting primary net IP", zap.Any("pod obj", pod), zap.Error(err))
		return
	}

	// Compute interest flags under RLock so we don't race with Reconcile/appendIncludeList
	// which mutate the namespace maps under Lock.
	m.RLock()
	annotated := m.podAnnotated(pod.Annotations())
	namespaced := m.nsOfInterest(pod.Namespace())
	m.RUnlock()

	if event.Type != cache.EventTypePodDeleted && !namespaced && !m.filterManager.HasIP(ip) && !annotated {
		return
	}

	handlePodEvent(event, m, pod, ip, annotated, namespaced)
}

func handlePodEvent(
	event *cache.CacheEvent, m *Module, pod *common.RetinaEndpoint,
	ip net.IP, annotated, namespaced bool,
) {
	if pod.Name() == common.APIServerEndpointName && pod.Namespace() == common.APIServerEndpointName {
		m.l.Debug("Ignoring apiserver endpoint")
		return
	}
	podCacheEntry := DirtyCachePod{
		IP:         ip,
		Annotated:  annotated,
		Namespaced: namespaced,
	}
	switch event.Type {
	case cache.EventTypePodAdded:
		// Pod is not annotated NOR is it namespaced (in crd or annotated).
		// This means that we have the stale pod ip in the filtermap so we should remove it.
		// This case should only occur when the pod annotation is removed since this is an EventTypePodAdded (also accounts for pod update)
		if !podCacheEntry.Annotated && !podCacheEntry.Namespaced {
			m.l.Info("Adding pod IP to DELETE dirty pods cache. Pod not annotated or in namespace of interest.", zap.String("pod name", pod.NamespacedName()))
			m.dirtyPods.ToDelete(ip.String(), podCacheEntry)
			return
		}
		m.l.Info("Adding pod IP to ADD dirty pods cache", zap.String("pod name", pod.NamespacedName()))
		m.dirtyPods.ToAdd(podCacheEntry.IP.String(), podCacheEntry)
	case cache.EventTypePodDeleted:
		// Guard against spurious DELETE events during pod churn / IP reuse.
		// The cache (pkg/controllers/cache/cache.go) updates its maps synchronously
		// (epMap/ipToEpKey) and then publishes events asynchronously via a goroutine.
		// So when we process this DELETE, if a new pod already reused the IP, the
		// cache will still contain a valid entry. Deleting would incorrectly remove it.
		if endpoint := m.daemonCache.GetPodByIP(ip.String()); endpoint != nil {
			m.l.Debug("Ignoring DELETE for reused IP — pod still exists in cache",
				zap.String("deleted pod", pod.NamespacedName()),
				zap.String("ip", ip.String()),
				zap.String("cached pod", endpoint.NamespacedName()))
			return
		}
		m.l.Info("Adding pod IP to DELETE dirty pods cache", zap.String("pod name", pod.NamespacedName()))
		m.dirtyPods.ToDelete(ip.String(), podCacheEntry)
	default:
		m.l.Warn("Unknown cache event type", zap.Any("event", event))
		return
	}
}

// Adds or removes pod ips from filtermanager
func (m *Module) applyDirtyPods() {
	m.Lock()
	defer m.Unlock()

	m.applyDirtyPodsAdd()
	m.applyDirtyPodsDelete()
}

// applyDirtyPodsAdd adds pod ips to filtermanager
// if the pod is annotated, then it should be added to the filtermanager with pod request metadata
// if the pod is a namespace of interest, then it should be added to the filtermanager with default request metadata
// there can be overlap here, since if a pod is annotated, and the namespace is annotated, we do not want to remove
// the pod ip from the filtermanager if only one of the annotations is removed.
func (m *Module) applyDirtyPodsAdd() {
	adds := m.dirtyPods.GetAddList()
	if len(adds) > 0 {
		podsToAdd := make([]net.IP, 0)
		podsToAddNamespaced := make([]net.IP, 0)
		for _, entry := range adds {
			podEntry := entry.(DirtyCachePod)
			if podEntry.Annotated {
				podsToAdd = append(podsToAdd, podEntry.IP)
			}
			if podEntry.Namespaced {
				podsToAddNamespaced = append(podsToAddNamespaced, podEntry.IP)
			}
		}
		if len(podsToAdd) > 0 {
			m.l.Debug("Adding annotated pod IPs to filtermap", zap.String("IPs", fmt.Sprint(podsToAdd)))
			err := m.filterManager.AddIPs(podsToAdd, metricModuleReq, modulePodReqMetadata)
			if err != nil {
				m.l.Error("Error adding pod IP to filter manager", zap.Error(err))
			}
		}
		if len(podsToAddNamespaced) > 0 {
			m.l.Debug("Adding namespaced pod IPs to filtermap", zap.String("IPs", fmt.Sprint(podsToAddNamespaced)))
			err := m.filterManager.AddIPs(podsToAddNamespaced, metricModuleReq, moduleReqMetadata)
			if err != nil {
				m.l.Error("Error adding pod IP to filter manager", zap.Error(err))
			}
		}
	}
	m.dirtyPods.ClearAdd()
}

// applyDirtyPodsDelete deletes pod ips from filtermanager.
// Always attempts deletion with both metadata types (pod and namespace).
// The filtermanager cache makes extra deletes a safe no-op when the metadata doesn't exist.
func (m *Module) applyDirtyPodsDelete() {
	deletes := m.dirtyPods.GetDeleteList()
	if len(deletes) > 0 {
		ipsToDelete := make([]net.IP, 0, len(deletes))
		for _, entry := range deletes {
			podEntry := entry.(DirtyCachePod)
			ipsToDelete = append(ipsToDelete, podEntry.IP)
		}

		m.l.Debug("Deleting Ips in dirty pods from filtermap", zap.String("IPs", fmt.Sprint(ipsToDelete)))
		err := m.filterManager.DeleteIPs(ipsToDelete, metricModuleReq, modulePodReqMetadata)
		if err != nil {
			m.l.Error("Error deleting pod IP from filter manager", zap.Error(err))
		}
		err = m.filterManager.DeleteIPs(ipsToDelete, metricModuleReq, moduleReqMetadata)
		if err != nil {
			m.l.Error("Error deleting pod IP from filter manager", zap.Error(err))
		}
	}

	m.dirtyPods.ClearDelete()
}

// nsOfInterest checks if the namespace is in the included or excluded list.
// Included namespaces can be defined by CRD or automatically applied by annotated namespaces.
// When no namespace filters are configured (both lists empty), returns false — pods must be
// individually annotated or already present in the filtermap to be tracked.
func (m *Module) nsOfInterest(ns string) bool {
	if len(m.includedNamespaces) > 0 {
		if _, ok := m.includedNamespaces[ns]; ok {
			return true
		}
		return false
	}

	if len(m.excludedNamespaces) > 0 {
		if _, ok := m.excludedNamespaces[ns]; ok {
			return false
		}
		return true
	}

	return false
}

func (m *Module) podAnnotated(annotations map[string]string) bool {
	if m.daemonConfig == nil || !m.daemonConfig.EnableAnnotations {
		return false
	}

	if len(annotations) == 0 {
		return false
	}

	if val, ok := annotations[common.RetinaPodAnnotation]; ok && val == common.RetinaPodAnnotationValue {
		m.l.Debug("Pod is annotated with retina observe annotation", zap.Any("annotations", annotations))
		return true
	}

	return false
}

func (m *Module) podOfInterest(ip net.IP, annotations map[string]string) bool {
	fmHasIP := m.filterManager.HasIP(ip)
	return fmHasIP || m.podAnnotated(annotations)
}
