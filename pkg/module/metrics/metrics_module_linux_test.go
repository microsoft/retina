// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.
package metrics

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/cilium/cilium/pkg/hubble/container"
	api "github.com/microsoft/retina/crd/api/v1alpha1"
	"github.com/microsoft/retina/pkg/common"
	kcfg "github.com/microsoft/retina/pkg/config"
	"github.com/microsoft/retina/pkg/controllers/cache"
	"github.com/microsoft/retina/pkg/enricher"
	"github.com/microsoft/retina/pkg/log"
	"github.com/microsoft/retina/pkg/managers/filtermanager"
	"github.com/microsoft/retina/pkg/pubsub"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	clocktesting "k8s.io/utils/clock/testing"
)

const (
	testCfgFile = "../../config/testwith/config.yaml"
)

func TestPodDeletionRoutesMetricCleanup(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)

	t.Run("cleans metrics for every collector even when the pod has no IP", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		first := NewMockAdvMetricsInterface(ctrl)
		second := NewMockAdvMetricsInterface(ctrl)
		calls := make(chan struct{}, 2)
		first.EXPECT().DeletePodMetrics("ns", "pod").DoAndReturn(func(string, string) int {
			calls <- struct{}{}
			return 2
		})
		second.EXPECT().DeletePodMetrics("ns", "pod").DoAndReturn(func(string, string) int {
			calls <- struct{}{}
			return 1
		})

		m := &Module{
			RWMutex: &sync.RWMutex{},
			l:       log.Logger().Named("MetricModule"),
			registry: map[string]AdvMetricsInterface{
				"first":  first,
				"second": second,
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		fakeClock := clocktesting.NewFakeClock(time.Unix(1, 0))
		run := newPodMetricCleanupRun(ctx, fakeClock)
		m.podMetricCleanup = run
		m.wg.Add(1)
		go m.runPodMetricCleanup(run)
		defer func() {
			cancel()
			run.stop()
			m.wg.Wait()
		}()
		pod := common.NewRetinaEndpoint("pod", "ns", nil)
		m.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod))
		waitForCleanupTimer(t, fakeClock)
		fakeClock.Step(podMetricCleanupDelay)
		for range 2 {
			select {
			case <-calls:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for metric cleanup")
			}
		}
	})

	t.Run("rejects invalid identity", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		metric := NewMockAdvMetricsInterface(ctrl)
		m := &Module{
			RWMutex: &sync.RWMutex{},
			l:       log.Logger().Named("MetricModule"),
			registry: map[string]AdvMetricsInterface{
				podMetricTestRegistryKey: metric,
			},
		}
		m.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("", "ns", nil)))
		m.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, common.NewRetinaEndpoint("pod", "", nil)))
	})

	t.Run("IP reuse only protects filter cleanup", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		metric := NewMockAdvMetricsInterface(ctrl)
		daemonCache := cache.NewMockCacheInterface(ctrl)
		ip := net.IPv4(10, 0, 0, 1)
		replacement := common.NewRetinaEndpoint("replacement", "ns", &common.IPAddresses{IPv4: ip})
		cleanupDone := make(chan struct{})
		metric.EXPECT().DeletePodMetrics("ns", "deleted").DoAndReturn(func(string, string) int {
			close(cleanupDone)
			return 1
		})
		daemonCache.EXPECT().GetPodByIP(ip.String()).Return(replacement)

		m := &Module{
			RWMutex:     &sync.RWMutex{},
			l:           log.Logger().Named("MetricModule"),
			registry:    map[string]AdvMetricsInterface{podMetricTestRegistryKey: metric},
			daemonCache: daemonCache,
			dirtyPods:   common.NewDirtyCache(),
		}
		ctx, cancel := context.WithCancel(context.Background())
		fakeClock := clocktesting.NewFakeClock(time.Unix(1, 0))
		run := newPodMetricCleanupRun(ctx, fakeClock)
		m.podMetricCleanup = run
		m.wg.Add(1)
		go m.runPodMetricCleanup(run)
		defer func() {
			cancel()
			run.stop()
			m.wg.Wait()
		}()
		deleted := common.NewRetinaEndpoint("deleted", "ns", &common.IPAddresses{IPv4: ip})
		m.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, deleted))
		assert.Empty(t, m.dirtyPods.GetDeleteList())
		waitForCleanupTimer(t, fakeClock)
		fakeClock.Step(podMetricCleanupDelay)
		select {
		case <-cleanupDone:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for metric cleanup")
		}
	})
}

func TestAppendIncludeList(t *testing.T) {
	log.SetupZapLogger(log.GetDefaultLogOpts())
	cfg, err := kcfg.GetConfig(testCfgFile)
	assert.NotNil(t, cfg)
	assert.Nil(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	p := pubsub.NewMockPubSubInterface(ctrl)        //nolint:typecheck
	e := enricher.NewMockEnricherInterface(ctrl)    //nolint:typecheck
	fm := filtermanager.NewMockIFilterManager(ctrl) //nolint:typecheck
	c := cache.NewMockCacheInterface(ctrl)          //nolint:typecheck
	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	me := InitModule(
		context.Background(),
		cfg,
		p,
		e,
		fm,
		c,
	)
	assert.NotNil(t, me)

	me.appendIncludeList([]string{"test"})
}

func TestUpdateNamespaceLists(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	cfg, err := kcfg.GetConfig(testCfgFile)
	assert.NotNil(t, cfg)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)
	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	me := InitModule(
		context.Background(),
		cfg,
		p,
		e,
		fm,
		c,
	)

	assert.NotNil(t, me)

	testcases := []struct {
		description            string
		namespaces             []string
		wantIncludedNamespaces map[string]struct{}
	}{
		{
			"input 0 namespaces",
			[]string{},
			map[string]struct{}{},
		},
		{
			"input 1 namespace (add)",
			[]string{"ns1"},
			map[string]struct{}{"ns1": {}},
		},
		{
			"input 1 namespace different than previous (add 1 & remove 1)",
			[]string{"ns2"},
			map[string]struct{}{"ns2": {}},
		},
		{
			"input 2 namespaces (add 1)",
			[]string{"ns1", "ns2"},
			map[string]struct{}{"ns1": {}, "ns2": {}},
		},
		{
			"input 2 namespaces different than previous 2 (add 2 & remove 2)",
			[]string{"ns3", "ns4"},
			map[string]struct{}{"ns3": {}, "ns4": {}},
		},
		{
			"input 0 namespaces (remove 2)",
			[]string{},
			map[string]struct{}{},
		},
	}

	for _, test := range testcases {
		t.Run(test.description, func(t *testing.T) {
			spec := (&api.MetricsSpec{}).
				WithIncludedNamespaces(test.namespaces)
			me.updateNamespaceLists(spec)
			assert.Equal(t, test.wantIncludedNamespaces, me.includedNamespaces)
		})
	}
}

func TestPodCallBack(t *testing.T) {
	cfg, err := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true
	assert.NotNil(t, cfg)
	assert.Nil(t, err)
	log.SetupZapLogger(log.GetDefaultLogOpts())

	tests := []struct {
		name           string
		addObjs        []*common.RetinaEndpoint
		deleteObjs     []*common.RetinaEndpoint
		includeNslist  []string
		excludeNslist  []string
		deleteExpected []net.IP
		addExpected    []net.IP
		fmHasIP        bool
	}{
		{
			name: "test",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
			},
			includeNslist:  []string{"ns1"},
			deleteExpected: nil,
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
		},
		{
			name: "test2",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod2", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
			},
			includeNslist:  []string{"ns1"},
			deleteExpected: nil,
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
		},
		{
			name: "test3",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod2", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
			},
			deleteObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)}),
			},
			includeNslist:  []string{"ns1"},
			deleteExpected: []net.IP{net.IPv4(10, 0, 0, 2)},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
		},
		{
			name: "test4",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod2", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod2", "ns3", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 4)}),
			},
			deleteObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)}),
			},
			includeNslist:  []string{"ns1"},
			deleteExpected: []net.IP{net.IPv4(10, 0, 0, 2)},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
		},
		{
			name: "pod of interest namespace not of interest",
			addObjs: []*common.RetinaEndpoint{
				func() *common.RetinaEndpoint {
					ep := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)})
					ep.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})
					return ep
				}(),
			},
			includeNslist:  []string{"ns2"},
			deleteExpected: []net.IP{},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
		},
		{
			name: "pod not of interest and 1 namespace of interest",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod1", "ns2", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)}),
			},
			includeNslist:  []string{"ns2"},
			deleteExpected: []net.IP{},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 2)},
		},
		{
			name: "ns not of interest, pod not annotated, pod ip in filtermap",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
				common.NewRetinaEndpoint("pod1", "ns2", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)}),
			},
			includeNslist:  []string{"ns2"},
			deleteExpected: []net.IP{net.IPv4(10, 0, 0, 1)},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 2)},
			fmHasIP:        true,
		},
		{
			name: "pod and ns of interest",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
			},
			includeNslist:  []string{"ns1"},
			deleteExpected: []net.IP{},
			addExpected:    []net.IP{net.IPv4(10, 0, 0, 1)},
			fmHasIP:        true,
		},
		{
			name: "pod and ns not of interest, but fm has ip (annotation removed)",
			addObjs: []*common.RetinaEndpoint{
				common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)}),
			},
			includeNslist:  []string{"ns2"},
			deleteExpected: []net.IP{net.IPv4(10, 0, 0, 1)},
			addExpected:    []net.IP{},
			fmHasIP:        true,
		},
	}

	for _, tt := range tests {
		log.Logger().Info("***** Running test *****", zap.String("name", tt.name))
		ctrl := gomock.NewController(t)

		p := pubsub.NewMockPubSubInterface(ctrl)        //nolint:typecheck
		e := enricher.NewMockEnricherInterface(ctrl)    //nolint:typecheck
		fm := filtermanager.NewMockIFilterManager(ctrl) //nolint:typecheck
		c := cache.NewMockCacheInterface(ctrl)          //nolint:typecheck
		c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
		c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()
		fm.EXPECT().AddIPs([]net.IP{}, gomock.Any(), gomock.Any()).Return(nil).Times(1)
		fm.EXPECT().HasIP(gomock.Any()).Return(tt.fmHasIP).AnyTimes()
		if len(tt.addExpected) > 0 {
			fm.EXPECT().AddIPs(tt.addExpected, gomock.Any(), gomock.Any()).Return(nil).Times(1)
		}
		if len(tt.deleteExpected) > 0 {
			fm.EXPECT().DeleteIPs(tt.deleteExpected, gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		}

		me := &Module{
			RWMutex:       &sync.RWMutex{},
			l:             log.Logger().Named(string("MetricModule")),
			pubsub:        p,
			configs:       make([]*api.MetricsConfiguration, 0),
			enricher:      e,
			wg:            sync.WaitGroup{},
			registry:      make(map[string]AdvMetricsInterface),
			moduleCtx:     context.Background(),
			filterManager: fm,
			daemonCache:   c,
			dirtyPods:     common.NewDirtyCache(),
			pubsubPodSub:  "",
			daemonConfig:  cfg,
		}
		assert.NotNil(t, me)
		me.appendIncludeList(tt.includeNslist)
		for _, obj := range tt.addObjs {
			ev := cache.NewCacheEvent(cache.EventTypePodAdded, obj)
			me.PodCallBackFn(ev)
		}

		for _, obj := range tt.deleteObjs {
			ev := cache.NewCacheEvent(cache.EventTypePodDeleted, obj)
			me.PodCallBackFn(ev)
		}

		me.applyDirtyPods()

		ctrl.Finish()
	}
}

// Deletes pod ips for specific namespace, but confirms that delete is called for namespace request metadata
func TestModule_NamespaceAndPodUpdates(t *testing.T) {
	log.SetupZapLogger(log.GetDefaultLogOpts())
	ctrl := gomock.NewController(t)
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true
	p := pubsub.NewMockPubSubInterface(ctrl)        //nolint:typecheck
	e := enricher.NewMockEnricherInterface(ctrl)    //nolint:typecheck
	fm := filtermanager.NewMockIFilterManager(ctrl) //nolint:typecheck
	c := cache.NewMockCacheInterface(ctrl)          //nolint:typecheck
	ns1 := "ns1"
	ns2 := "ns2"

	includedNs := make(map[string]struct{})
	includedNs[ns1] = struct{}{}

	// adding new namespace with new pod ips
	c.EXPECT().GetIPsByNamespace(ns2).Times(1).Return([]net.IP{net.IPv4(10, 0, 0, 2)})
	fm.EXPECT().AddIPs([]net.IP{net.IPv4(10, 0, 0, 2)}, gomock.Any(), moduleReqMetadata).Times(1)
	c.EXPECT().GetIPsByNamespace(ns1).Times(1).Return([]net.IP{net.IPv4(10, 0, 0, 1)})
	fm.EXPECT().HasIP(gomock.Any()).Return(true).AnyTimes()

	// confirm specific calls to filter manager and cache with correct request metadata
	fm.EXPECT().DeleteIPs([]net.IP{net.IPv4(10, 0, 0, 1)}, gomock.Any(), moduleReqMetadata).Times(1)
	// fm.EXPECT().DeleteIPs([]net.IP{net.IPv4(10, 0, 0, 2)}, gomock.Any(), modulePodReqMetadata).Times(1)

	me := &Module{
		RWMutex:            &sync.RWMutex{},
		l:                  log.Logger().Named(string("MetricModule")),
		pubsub:             p,
		configs:            make([]*api.MetricsConfiguration, 0),
		enricher:           e,
		wg:                 sync.WaitGroup{},
		registry:           make(map[string]AdvMetricsInterface),
		moduleCtx:          context.Background(),
		filterManager:      fm,
		daemonCache:        c,
		dirtyPods:          common.NewDirtyCache(),
		pubsubPodSub:       "",
		daemonConfig:       cfg,
		includedNamespaces: includedNs,
	}
	podobj := common.NewRetinaEndpoint("pod1", ns1, &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)})
	podobj.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})
	podobj2 := common.NewRetinaEndpoint("pod2", ns2, &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)})
	podobj2.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})

	ev := cache.NewCacheEvent(cache.EventTypePodAdded, podobj)
	ev2 := cache.NewCacheEvent(cache.EventTypePodAdded, podobj2)

	// add pod1 and pod2 to fm (annotations)
	me.PodCallBackFn(ev)
	me.PodCallBackFn(ev2)

	// add ns2 to include list, but also remove ns1 from fm
	me.appendIncludeList([]string{ns2})

	// remove annotation
	podobj2.SetAnnotations(map[string]string{})
	ev3 := cache.NewCacheEvent(cache.EventTypePodAdded, podobj2)
	me.PodCallBackFn(ev3)

	ctrl.Finish()
}

func TestModule_Reconcile(t *testing.T) {
	log.SetupZapLogger(log.GetDefaultLogOpts())
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	l := log.Logger().Named("test")

	testDropMetric := &DropCountMetrics{
		baseMetricInterface: &baseMetricObject{
			advEnable: true,
			ctxOptions: &api.MetricsContextOptions{
				MetricName:        "drop_count",
				SourceLabels:      []string{"ip"},
				DestinationLabels: []string{"pod"},
				AdditionalLabels:  []string{"namespace"},
			},
		},
	}
	testDropMetric.Init("drop_count")
	testDropMetricBytes := &DropCountMetrics{
		baseMetricInterface: &baseMetricObject{
			advEnable: true,
			ctxOptions: &api.MetricsContextOptions{
				MetricName:   "drop_bytes",
				SourceLabels: []string{"ip"},
			},
		},
	}
	testDropMetricBytes.Init("drop_bytes")
	testForwardMetric := &ForwardMetrics{
		baseMetricInterface: &baseMetricObject{
			advEnable: true,
			ctxOptions: &api.MetricsContextOptions{
				MetricName:        "forward_count",
				SourceLabels:      []string{"ip"},
				DestinationLabels: []string{"pod"},
				AdditionalLabels:  []string{"namespace"},
			},
		},
	}
	testForwardMetric.Init("forward_count")
	testForwardMetricBytes := &ForwardMetrics{
		baseMetricInterface: &baseMetricObject{
			advEnable: true,
			ctxOptions: &api.MetricsContextOptions{
				MetricName:   "forward_bytes",
				SourceLabels: []string{"ip"},
			},
		},
	}
	testForwardMetricBytes.Init("forward_bytes")

	tests := []struct {
		name          string
		spec          *api.MetricsSpec
		m             *Module
		expectErr     bool
		expectNoCalls bool
	}{
		{
			name: "Registry is empty and no error",
			spec: &api.MetricsSpec{
				ContextOptions: []api.MetricsContextOptions{
					{
						MetricName:        "drop_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
				},
			},
			m: &Module{
				RWMutex:   &sync.RWMutex{},
				registry:  make(map[string]AdvMetricsInterface),
				l:         l,
				moduleCtx: context.Background(),
			},
			expectErr: false,
		},
		{
			name: "Registry is not empty and no error",
			spec: &api.MetricsSpec{
				ContextOptions: []api.MetricsContextOptions{
					{
						MetricName:        "drop_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
					{
						MetricName:        "forward_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
				},
			},
			m: &Module{
				RWMutex: &sync.RWMutex{},
				registry: map[string]AdvMetricsInterface{
					"drop_count":    testDropMetric,
					"forward_count": testForwardMetric,
				},
				moduleCtx: context.Background(),
				l:         l,
			},
			expectErr: false,
		},
		{
			name: "Registry is not empty and no error for bytes",
			spec: &api.MetricsSpec{
				ContextOptions: []api.MetricsContextOptions{
					{
						MetricName:        "drop_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
					{
						MetricName:   "drop_bytes",
						SourceLabels: []string{"ip"},
					},
					{
						MetricName:        "forward_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
					{
						MetricName:   "forward_bytes",
						SourceLabels: []string{"ip"},
					},
				},
			},
			m: &Module{
				RWMutex: &sync.RWMutex{},
				registry: map[string]AdvMetricsInterface{
					"drop_count":    testDropMetric,
					"drop_bytes":    testDropMetricBytes,
					"forward_count": testForwardMetric,
					"forward_bytes": testForwardMetricBytes,
				},
				moduleCtx: context.Background(),
				l:         l,
			},
			expectErr: false,
		},
		{
			name: "Registry is not empty and error for invalid name",
			spec: &api.MetricsSpec{
				ContextOptions: []api.MetricsContextOptions{
					{
						MetricName:        "drop_hello",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
					{
						MetricName:   "drop_bytes",
						SourceLabels: []string{"ip"},
					},
					{
						MetricName:        "forward_count",
						SourceLabels:      []string{"ip", "pod"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
					{
						MetricName:   "forward_hi",
						SourceLabels: []string{"ip"},
					},
				},
			},
			m: &Module{
				RWMutex: &sync.RWMutex{},
				registry: map[string]AdvMetricsInterface{
					"drop_count":    testDropMetric,
					"drop_bytes":    testDropMetricBytes,
					"forward_count": testForwardMetric,
					"forward_bytes": testForwardMetricBytes,
				},
				moduleCtx: context.Background(),
				l:         l,
			},
			expectErr: true,
		},
		{
			name: "Expect no change for spec the same",
			spec: &api.MetricsSpec{
				ContextOptions: []api.MetricsContextOptions{
					{
						MetricName:        "drop_count",
						SourceLabels:      []string{"ip"},
						DestinationLabels: []string{"pod"},
						AdditionalLabels:  []string{"namespace"},
					},
				},
			},
			m: &Module{
				RWMutex: &sync.RWMutex{},
				registry: map[string]AdvMetricsInterface{
					"drop_count": testDropMetric,
				},
				moduleCtx: context.Background(),
				l:         l,
				currentSpec: &api.MetricsSpec{
					ContextOptions: []api.MetricsContextOptions{
						{
							MetricName:        "drop_count",
							SourceLabels:      []string{"ip"},
							DestinationLabels: []string{"pod"},
							AdditionalLabels:  []string{"namespace"},
						},
					},
				},
			},
			expectErr:     false,
			expectNoCalls: true,
		},
	}

	for _, tt := range tests {
		log.Logger().Info("***** Running test *****", zap.String("name", tt.name))
		p := pubsub.NewMockPubSubInterface(ctrl)        //nolint:typecheck
		e := enricher.NewMockEnricherInterface(ctrl)    //nolint:typecheck
		fm := filtermanager.NewMockIFilterManager(ctrl) //nolint:typecheck
		c := cache.NewMockCacheInterface(ctrl)          //nolint:typecheck
		tt.m.pubsub = p
		tt.m.enricher = e
		tt.m.filterManager = fm
		tt.m.daemonCache = c
		tt.m.dirtyPods = common.NewDirtyCache()
		testRing := container.NewRing(container.Capacity1)
		testRingReader := container.NewRingReader(testRing, 0)
		p.EXPECT().Subscribe(gomock.Any(), gomock.Any()).Return("test").AnyTimes()
		p.EXPECT().Unsubscribe(gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
		e.EXPECT().ExportReader().AnyTimes().Return(testRingReader)

		if tt.expectNoCalls {
			p.EXPECT().Subscribe(gomock.Any(), gomock.Any()).Times(0)
			e.EXPECT().ExportReader().Times(0)
		}

		err := tt.m.Reconcile(tt.spec)
		if err != nil && !tt.expectErr {
			t.Errorf("unexpected error: %v", err)
		}
		if tt.m.ctxCancel != nil {
			tt.m.ctxCancel()
			tt.m.wg.Wait()
		}
	}
}

func TestPodAnnotated(t *testing.T) {
	log.SetupZapLogger(log.GetDefaultLogOpts())
	l := log.Logger().Named("test")
	// test podAnnotated function
	tests := []struct {
		name        string
		annotations map[string]string
		m           *Module
		expected    bool
	}{
		{
			name: "pod annotated disabled annotations",
			annotations: map[string]string{
				common.RetinaPodAnnotation: common.RetinaPodAnnotationValue,
			},
			m:        &Module{},
			expected: false,
		},
		{
			name: "pod annotated",
			annotations: map[string]string{
				common.RetinaPodAnnotation: common.RetinaPodAnnotationValue,
			},
			m: &Module{
				daemonConfig: &kcfg.Config{
					EnableAnnotations: true,
				},
				l: l,
			},
			expected: true,
		},
		{
			name: "pod not annotated",
			annotations: map[string]string{
				common.RetinaPodAnnotation: "test",
			},
			m:        &Module{},
			expected: false,
		},
	}
	for _, tt := range tests {
		l.Info("***** Running test *****", zap.String("name", tt.name))
		assert.Equal(t, tt.expected, tt.m.podAnnotated(tt.annotations))
	}
}

func TestNsOfInterest(t *testing.T) {
	_, _ = log.SetupZapLogger(log.GetDefaultLogOpts())

	tests := []struct {
		name               string
		includedNamespaces map[string]struct{}
		excludedNamespaces map[string]struct{}
		ns                 string
		expected           bool
	}{
		{
			name:               "no filters configured (empty maps) - no namespace is of interest",
			includedNamespaces: map[string]struct{}{},
			excludedNamespaces: map[string]struct{}{},
			ns:                 "default",
			expected:           false,
		},
		{
			name:               "no filters configured (nil maps) - no namespace is of interest",
			includedNamespaces: nil,
			excludedNamespaces: nil,
			ns:                 "default",
			expected:           false,
		},
		{
			name:               "included namespace matches",
			includedNamespaces: map[string]struct{}{"ns1": {}},
			ns:                 "ns1",
			expected:           true,
		},
		{
			name:               "included namespace does not match",
			includedNamespaces: map[string]struct{}{"ns1": {}},
			ns:                 "ns2",
			expected:           false,
		},
		{
			name:               "excluded namespace matches - should not be of interest",
			excludedNamespaces: map[string]struct{}{"ns1": {}},
			ns:                 "ns1",
			expected:           false,
		},
		{
			name:               "excluded namespace does not match - should be of interest",
			excludedNamespaces: map[string]struct{}{"ns1": {}},
			ns:                 "ns2",
			expected:           true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &Module{
				includedNamespaces: tt.includedNamespaces,
				excludedNamespaces: tt.excludedNamespaces,
			}
			assert.Equal(t, tt.expected, m.nsOfInterest(tt.ns))
		})
	}
}

func TestAppendExcludeList(t *testing.T) {
	_, _ = log.SetupZapLogger(log.GetDefaultLogOpts())
	cfg, err := kcfg.GetConfig(testCfgFile)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	c.EXPECT().GetAllNamespaces().Return([]string{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	testcases := []struct {
		description            string
		namespaces             []string
		wantExcludedNamespaces map[string]struct{}
	}{
		{
			"input 0 namespaces",
			[]string{},
			map[string]struct{}{},
		},
		{
			"input 1 namespace (add)",
			[]string{"ns1"},
			map[string]struct{}{"ns1": {}},
		},
		{
			"input 1 namespace different than previous (add 1 & remove 1)",
			[]string{"ns2"},
			map[string]struct{}{"ns2": {}},
		},
		{
			"input 2 namespaces (add 1)",
			[]string{"ns1", "ns2"},
			map[string]struct{}{"ns1": {}, "ns2": {}},
		},
		{
			"input 0 namespaces (remove all)",
			[]string{},
			map[string]struct{}{},
		},
	}

	for _, test := range testcases {
		t.Run(test.description, func(t *testing.T) {
			me.appendExcludeList(test.namespaces)
			assert.Equal(t, test.wantExcludedNamespaces, me.excludedNamespaces)
		})
	}
}

func TestUpdateNamespaceListsExclude(t *testing.T) {
	_, _ = log.SetupZapLogger(log.GetDefaultLogOpts())
	cfg, err := kcfg.GetConfig(testCfgFile)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	c.EXPECT().GetAllNamespaces().Return([]string{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	testcases := []struct {
		description            string
		spec                   *api.MetricsSpec
		wantIncludedNamespaces map[string]struct{}
		wantExcludedNamespaces map[string]struct{}
	}{
		{
			"exclude only - should populate excludedNamespaces",
			&api.MetricsSpec{
				Namespaces: api.MetricsNamespaces{
					Exclude: []string{"ns1"},
				},
			},
			map[string]struct{}{},
			map[string]struct{}{"ns1": {}},
		},
		{
			"neither set - both empty",
			&api.MetricsSpec{},
			map[string]struct{}{},
			map[string]struct{}{},
		},
	}

	for _, test := range testcases {
		t.Run(test.description, func(t *testing.T) {
			me.updateNamespaceLists(test.spec)
			assert.Equal(t, test.wantIncludedNamespaces, me.includedNamespaces)
			assert.Equal(t, test.wantExcludedNamespaces, me.excludedNamespaces)
		})
	}
}

func TestPodCallBackExclude(t *testing.T) {
	_, _ = log.SetupZapLogger(log.GetDefaultLogOpts())
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	c.EXPECT().GetAllNamespaces().Return([]string{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	// Setup exclude list via updateNamespaceLists
	spec := &api.MetricsSpec{
		Namespaces: api.MetricsNamespaces{
			Exclude: []string{"ns1"},
		},
	}
	me.updateNamespaceLists(spec)

	// Pod in non-excluded namespace should be tracked
	pod1 := common.NewRetinaEndpoint("pod1", "default", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	adds := me.dirtyPods.GetAddList()
	assert.Len(t, adds, 1, "pod in non-excluded namespace should be added to dirty pods")

	// Pod in excluded namespace should NOT be tracked
	pod2 := common.NewRetinaEndpoint("pod2", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 2)})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod2))
	adds = me.dirtyPods.GetAddList()
	assert.Len(t, adds, 1, "pod in excluded namespace should not be added to dirty pods")
}

func TestDeletePodAfterNamespaceRemoved(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = false

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	// appendIncludeList(["ns1"]) will add namespace IPs
	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{}).Times(1)
	fm.EXPECT().AddIPs([]net.IP{}, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	// PodAdded: add with namespace metadata
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// appendIncludeList([]) removes ns1
	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{ip1}).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// PodDeleted: applyDirtyPodsDelete should attempt both metadata types
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	// Add pod in tracked namespace
	me.appendIncludeList([]string{"ns1"})
	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	// Remove namespace from include list
	me.appendIncludeList([]string{})

	// Delete pod — ns no longer of interest
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods()
}

func TestDeletePodAfterAnnotationRemovedDirectDelete(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	// PodAdded: add with pod metadata (annotated, ns not of interest)
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	// PodDeleted: applyDirtyPodsDelete should attempt both metadata types
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	// Add annotated pod
	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	pod1.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	// Delete pod with annotation already removed (no intermediate update event)
	pod1NoAnnotation := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1NoAnnotation))
	me.applyDirtyPods()
}

func TestDeletePodTrackedByBothAfterNamespaceRemoved(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	// appendIncludeList(["ns1"]) initial setup
	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{}).Times(1)
	fm.EXPECT().AddIPs([]net.IP{}, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	// PodAdded: add with both metadata types (annotated + namespaced)
	fm.EXPECT().HasIP(gomock.Any()).Return(true).AnyTimes()
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// appendIncludeList([]) removes ns1
	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{ip1}).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// PodDeleted: applyDirtyPodsDelete should attempt both metadata types
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	// Add annotated pod in tracked namespace
	me.appendIncludeList([]string{"ns1"})
	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	pod1.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	// Remove namespace from include list
	me.appendIncludeList([]string{})

	// Delete pod — annotation still present but ns no longer of interest
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods()
}

func TestDeletePodNeverTracked(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = false

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:            &sync.RWMutex{},
		l:                  log.Logger().Named("MetricModule"),
		pubsub:             p,
		configs:            make([]*api.MetricsConfiguration, 0),
		enricher:           e,
		wg:                 sync.WaitGroup{},
		registry:           make(map[string]AdvMetricsInterface),
		moduleCtx:          context.Background(),
		filterManager:      fm,
		daemonCache:        c,
		dirtyPods:          common.NewDirtyCache(),
		pubsubPodSub:       "",
		daemonConfig:       cfg,
		includedNamespaces: map[string]struct{}{"ns1": {}},
	}

	// Delete a pod in ns2 (not tracked, never added)
	pod1 := common.NewRetinaEndpoint("pod1", "ns2", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods()
}

func TestNormalPodLifecycleInTrackedNamespace(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = false

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{}).Times(1)
	fm.EXPECT().AddIPs([]net.IP{}, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)
	// Allow the extra modulePodReqMetadata delete (no-op) after fix
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).AnyTimes()
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	me.appendIncludeList([]string{"ns1"})
	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods()
}

func TestAnnotatedPodNormalLifecycle(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), modulePodReqMetadata).Return(nil).Times(1)
	// Allow the extra moduleReqMetadata delete (no-op) after fix
	fm.EXPECT().DeleteIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).AnyTimes()
	// Pod is genuinely deleted — GetPodByIP returns nil
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	pod1.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods()
}

// TestSpuriousDeleteIPReuse verifies that a DELETE event is ignored when the
// daemon cache still contains a pod at the same IP (IP reuse by a new pod).
func TestSpuriousDeleteIPReuse(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = false

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	ip1 := net.IPv4(10, 0, 0, 1)

	// Setup tracked namespace
	c.EXPECT().GetIPsByNamespace("ns1").Return([]net.IP{}).Times(1)
	fm.EXPECT().AddIPs([]net.IP{}, gomock.Any(), gomock.Any()).Return(nil).Times(1)
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	fm.EXPECT().AddIPs([]net.IP{ip1}, gomock.Any(), moduleReqMetadata).Return(nil).Times(1)

	// Pod still exists in daemon cache (IP reused) — GetPodByIP returns a valid endpoint.
	// No DeleteIPs calls should occur because the DELETE event is skipped.
	newPod := common.NewRetinaEndpoint("pod2", "ns1", &common.IPAddresses{IPv4: ip1})
	c.EXPECT().GetPodByIP(ip1.String()).Return(newPod).Times(1)

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	me.appendIncludeList([]string{"ns1"})

	// Add original pod
	pod1 := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: ip1})
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod1))
	me.applyDirtyPods()

	// Simulate spurious DELETE — daemon cache already has pod2 at the same IP.
	// The DELETE should be ignored; dirty pods delete list should remain empty.
	me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodDeleted, pod1))
	me.applyDirtyPods() // No DeleteIPs expected
}

// TestPodCallBackConcurrentWithReconcile verifies that PodCallBackFn (which reads
// namespace maps under RLock) does not race with appendIncludeList (which mutates
// them under Lock). Run with -race to detect data races.
func TestPodCallBackConcurrentWithReconcile(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()
	cfg, _ := kcfg.GetConfig(testCfgFile)
	cfg.EnableAnnotations = true

	p := pubsub.NewMockPubSubInterface(ctrl)
	e := enricher.NewMockEnricherInterface(ctrl)
	fm := filtermanager.NewMockIFilterManager(ctrl)
	c := cache.NewMockCacheInterface(ctrl)

	c.EXPECT().GetIPsByNamespace(gomock.Any()).Return([]net.IP{}).AnyTimes()
	fm.EXPECT().AddIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().DeleteIPs(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()
	fm.EXPECT().HasIP(gomock.Any()).Return(false).AnyTimes()
	c.EXPECT().GetPodByIP(gomock.Any()).Return(nil).AnyTimes()

	me := &Module{
		RWMutex:       &sync.RWMutex{},
		l:             log.Logger().Named("MetricModule"),
		pubsub:        p,
		configs:       make([]*api.MetricsConfiguration, 0),
		enricher:      e,
		wg:            sync.WaitGroup{},
		registry:      make(map[string]AdvMetricsInterface),
		moduleCtx:     context.Background(),
		filterManager: fm,
		daemonCache:   c,
		dirtyPods:     common.NewDirtyCache(),
		pubsubPodSub:  "",
		daemonConfig:  cfg,
	}

	me.appendIncludeList([]string{"ns1"})

	pod := common.NewRetinaEndpoint("pod1", "ns1", &common.IPAddresses{IPv4: net.IPv4(10, 0, 0, 1)})
	pod.SetAnnotations(map[string]string{common.RetinaPodAnnotation: common.RetinaPodAnnotationValue})

	// Run PodCallBackFn and appendIncludeList concurrently.
	// With -race this will catch any unprotected map access.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			me.PodCallBackFn(cache.NewCacheEvent(cache.EventTypePodAdded, pod))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 100; i++ {
			me.Lock()
			me.appendIncludeList([]string{"ns1", "ns2"})
			me.Unlock()
		}
	}()
	wg.Wait()
}
