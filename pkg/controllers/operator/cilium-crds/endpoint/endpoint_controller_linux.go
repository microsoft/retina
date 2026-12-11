// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package endpointcontroller

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"log/slog"
	"net/netip"
	"reflect"
	"sync"
	"time"

	"github.com/microsoft/retina/pkg/controllers/operator/cilium-crds/cache"

	"github.com/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/cilium/cilium/pkg/k8s"
	ciliumio "github.com/cilium/cilium/pkg/k8s/apis/cilium.io"
	ciliumv2 "github.com/cilium/cilium/pkg/k8s/apis/cilium.io/v2"
	k8sClient "github.com/cilium/cilium/pkg/k8s/client"
	"github.com/cilium/cilium/pkg/k8s/client/clientset/versioned"
	"github.com/cilium/cilium/pkg/k8s/resource"
	slim_corev1 "github.com/cilium/cilium/pkg/k8s/slim/k8s/api/core/v1"
	slim_clientset "github.com/cilium/cilium/pkg/k8s/slim/k8s/client/clientset/versioned"
	"github.com/cilium/cilium/pkg/labels"
	"github.com/cilium/cilium/pkg/labelsfilter"
	ciliumtypes "github.com/cilium/cilium/pkg/types"
	"github.com/cilium/hive/cell"
	"github.com/cilium/workerpool"
	retinalog "github.com/microsoft/retina/pkg/log"
)

const (
	RequestTimeout = 15 * time.Second
	MaxWorkers     = 20

	// useOwnerReferences determines whether we set the ownerReferences field on CiliumEndpoints to the Pod that it is associated with.
	// With this, k8s will automatically delete the CiliumEndpoint when the Pod is deleted.
	// Not sure if this useful. Could be required for endpointgc.Cell?
	useOwnerReferences = false
)

var ErrClientsetDisabled = errors.New("failure due to clientset disabled")

// Backoff between attempts to read a valid cilium-config. Variables so tests can shorten them.
var (
	operatorIdentitiesSetupInitialBackoff = time.Second
	operatorIdentitiesSetupMaxBackoff     = time.Minute
)

// endpointReconciler managed the lifecycle of CiliumEndpoints and CiliumIdentities from Pods.
type endpointReconciler struct {
	*sync.Mutex
	l                   *slog.Logger
	clientset           versioned.Interface
	ciliumSlimClientSet slim_clientset.Interface
	// k8sClient reads kube-system/cilium-config when ReuseOperatorIdentities is set.
	k8sClient kubernetes.Interface
	// podEvents represents Pod CRUD events relayed from the Pod controller. If the Pod was deleted, the PodCacheObject.Pod field will be nil
	podEvents chan cache.PodCacheObject
	// ciliumEndpoints has a store of CiliumEndpoints in API Server
	ciliumEndpoints resource.Resource[*ciliumv2.CiliumEndpoint]

	// pods is a store of Pods in API Server
	pods resource.Resource[*slim_corev1.Pod]

	// namespace is a store of Namespaces in API Server
	namespaces resource.Resource[*slim_corev1.Namespace]

	identityManager *IdentityManager

	// store of processed pods and namespaces
	// processedPodCache map in store pod key to PodEndpoint.
	// It contains only pods which we have processed via Pod events.
	// It contains endpoint goal state, and is independent of ciliumEndpoints store.
	// When endpointReconciler is leading, all endpoint state should be in API Server.
	store *Store

	wp *workerpool.WorkerPool
	// setupDone is closed when the ReuseOperatorIdentities setup task exits.
	setupDone chan struct{}

	cfg Config
	// windowsNodes caches whether a node runs Windows (node OS does not change). Guarded by Mutex.
	windowsNodes map[string]bool
}

type params struct {
	cell.In

	Lifecycle       cell.Lifecycle
	Clientset       k8sClient.Clientset
	CiliumEndpoints resource.Resource[*ciliumv2.CiliumEndpoint]
	Namespaces      resource.Resource[*slim_corev1.Namespace]
	Pods            resource.Resource[*slim_corev1.Pod]
	Config          Config
}

func registerEndpointController(p params) error {
	if !p.Clientset.IsEnabled() {
		return ErrClientsetDisabled
	}

	l := retinalog.SlogLogger().With("component", "endpointcontroller")
	r := &endpointReconciler{
		Mutex:               &sync.Mutex{},
		l:                   l,
		clientset:           p.Clientset,
		ciliumSlimClientSet: p.Clientset.Slim(),
		k8sClient:           p.Clientset,
		ciliumEndpoints:     p.CiliumEndpoints,
		pods:                p.Pods,
		namespaces:          p.Namespaces,
		store:               NewStore(),
		cfg:                 p.Config,
		windowsNodes:        make(map[string]bool),
	}

	l.Info("endpoint controller config",
		WindowsOnlyEndpoints, p.Config.WindowsOnlyEndpoints,
		ReuseOperatorIdentities, p.Config.ReuseOperatorIdentities,
	)
	if p.Config.ReuseOperatorIdentities && !p.Config.WindowsOnlyEndpoints {
		l.Warn("--" + ReuseOperatorIdentities + " is set without --" + WindowsOnlyEndpoints +
			"; CiliumEndpoints are also created for Pods on Linux nodes and compete with the Cilium agent")
	}

	p.Lifecycle.Append(r)

	return nil
}

func (r *endpointReconciler) Start(ctx cell.HookContext) error {
	if !r.cfg.ReuseOperatorIdentities {
		// NOTE: we must create IdentityManager on leader election since its allocator auto-starts on creation.
		// There is a way to disable auto-start but then there is no exposed function to simply start().
		im, err := NewIdentityManager(ctx, r.l, r.clientset, false)
		if err != nil {
			return errors.Wrap(err, "failed to create identity manager")
		}

		r.identityManager = im

		// making sure we have only one thread running at a time.
		r.wp = workerpool.New(MaxWorkers)
		return r.startControllers()
	}

	r.setupDone = make(chan struct{})
	r.wp = workerpool.New(MaxWorkers)
	// cilium-config may be missing or invalid; retry in the background so the operator keeps running.
	if err := r.wp.Submit("operator-identities-setup", r.runOperatorIdentitiesSetup); err != nil {
		close(r.setupDone)
		r.l.Error("failed to submit operator identities setup task", "error", err)
	}

	return nil
}

// runOperatorIdentitiesSetup reads cilium-config until it is valid, then starts the controllers.
// It configures process-global label filtering, so the controllers start only after it succeeds.
func (r *endpointReconciler) runOperatorIdentitiesSetup(ctx context.Context) error {
	defer close(r.setupDone)

	backoff := operatorIdentitiesSetupInitialBackoff
	var lastErr string
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, RequestTimeout)
		err := r.setupOperatorIdentities(attemptCtx)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}

		msg := "failed to set up --" + ReuseOperatorIdentities + "; Windows CiliumEndpoints are not managed until " +
			ciliumConfigNamespace + "/" + ciliumConfigName + " is fixed"
		if err.Error() != lastErr {
			r.l.Error(msg, "error", err, "retryIn", backoff)
			lastErr = err.Error()
		} else {
			r.l.Debug(msg, "error", err, "retryIn", backoff)
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, operatorIdentitiesSetupMaxBackoff)
	}

	im, err := NewIdentityManager(ctx, r.l, r.clientset, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		r.l.Error("failed to create identity manager; Windows CiliumEndpoints are not managed", "error", err)
		return nil
	}
	r.identityManager = im

	if err := r.startControllers(); err != nil {
		if errors.Is(err, workerpool.ErrClosed) || errors.Is(err, context.Canceled) {
			return nil
		}
		r.l.Error("failed to start endpoint controllers", "error", err)
	}
	return nil
}

func (r *endpointReconciler) startControllers() error {
	if err := r.wp.Submit("namespace-controller", r.runNamespaceEvents); err != nil {
		return errors.Wrap(err, "failed to submit task to namespace workerpool")
	}

	if err := r.wp.Submit("endpoint-reconciler", r.run); err != nil {
		return errors.Wrap(err, "failed to submit task to endpoint workerpool")
	}

	return nil
}

func (r *endpointReconciler) Stop(_ cell.HookContext) error {
	if r.wp == nil {
		return nil
	}
	if err := r.wp.Close(); err != nil {
		return errors.Wrap(err, "failed to stop endpoint workerpool")
	}

	return nil
}

func (r *endpointReconciler) run(pctx context.Context) error {
	r.l.Info("start to reconcile Pods for CiliumEndpoints")

	podEvents := r.pods.Events(pctx)

	for {
		select {
		case ev, ok := <-podEvents:
			if !ok {
				r.l.Info("Pod Events channel is closed. Stopping reconciling Pods for CiliumEndpoints")
				return nil
			}

			if ev.Object != nil && ev.Object.Spec.HostNetwork {
				r.l.Debug("pod is host networked, skipping", "podKey", ev.Key.String())
				ev.Done(nil)
				continue
			}

			err := r.wp.Submit("pod-event-handler", func(ctx context.Context) error {
				return r.runEventHandler(ctx, ev)
			})
			if err != nil {
				r.l.Error("failed to submit pod event handler", "error", err, "podKey", ev.Key.String())
			}

		case <-pctx.Done():
			r.l.Info("stop reconciling Pods for CiliumEndpoints")
			return nil
		}
	}
}

func (r *endpointReconciler) runEventHandler(pctx context.Context, ev resource.Event[*slim_corev1.Pod]) error {
	var err error
	ctx, cancel := context.WithTimeout(pctx, RequestTimeout)
	switch ev.Kind {
	case resource.Sync:
		// Ignore the update/
	case resource.Upsert:
		// HANDLE UPSERT
		if ev.Object != nil && ev.Object.Spec.HostNetwork {
			r.l.Debug("pod is host networked, skipping", "podKey", ev.Key.String())
		} else {
			err = r.ReconcilePod(ctx, ev.Key, ev.Object)
		}
	case resource.Delete:
		err = r.HandlePodDelete(ctx, ev.Key)
	}
	cancel()

	if errors.Is(err, ErrIdentityNotFound) {
		r.l.Info("identity not yet created by cilium-operator, requeuing pod", "error", err, "podKey", ev.Key.String())
	} else if err != nil {
		r.l.Error("error creating cilium endpoint. requeuing pod", "error", err, "podKey", ev.Key.String())
	}
	ev.Done(err)

	return nil
}

func (r *endpointReconciler) runNamespaceEvents(pctx context.Context) error {
	r.l.Info("start to reconcile Namespaces for CiliumEndpoints")

	namespaceEvents := r.namespaces.Events(pctx)

	for {
		select {
		case ev, ok := <-namespaceEvents:
			if !ok {
				r.l.Info("Namespace Events channel is closed. Stopping reconciling Namespaces for CiliumEndpoints")
				return nil
			}

			var err error
			ctx, cancel := context.WithTimeout(pctx, RequestTimeout)
			switch ev.Kind {
			case resource.Sync:
				// Ignore the update/
			case resource.Upsert:
				// HANDLE UPSERT
				err = r.reconcileNamespace(ctx, ev.Object)
			case resource.Delete:
				err = r.handleNamespaceDelete(ctx, ev.Key.Name)
			}
			cancel()

			if errors.Is(err, ErrIdentityNotFound) {
				r.l.Info("identity not yet created by cilium-operator, requeuing namespace", "error", err, "namespaceKey", ev.Key.String())
			} else if err != nil {
				r.l.Error("error creating cilium endpoint. requeuing namespace", "error", err, "namespaceKey", ev.Key.String())
			}
			ev.Done(err)
		case <-pctx.Done():
			r.l.Info("stop reconciling Namespaces for CiliumEndpoints")
			return nil
		}
	}
}

func (r *endpointReconciler) ReconcilePodsInNamespace(ctx context.Context, namespace string) error {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	r.l.Debug("reconciling pods in namespace", "namespace", namespace)
	podList := r.store.ListPodKeysByNamespace(namespace)
	var errs []error
	for _, podKey := range podList {
		pod, ok := r.store.GetPod(podKey)
		if !ok {
			r.l.Debug("pod not found in cache, skipping", "podKey", podKey.String())
			continue
		}

		if pod.toDelete {
			r.l.Debug("pod marked for deletion, skipping", "podKey", podKey.String())
			continue
		}

		newPEP := pod.deepCopy()
		endpointsLabels, err := r.ciliumEndpointsLabels(ctx, pod.podObj)
		if err != nil {
			if errors.Is(err, ErrIdentityNotFound) {
				r.l.Debug("assigned identity not found for pod in namespace", "error", err, "podKey", podKey.String())
			} else {
				r.l.Error("failed to get pod labels", "error", err, "podKey", podKey.String())
			}
			errs = append(errs, errors.Wrapf(err, "failed to get labels for pod %s", podKey.String()))
			continue
		}
		newPEP.lbls = endpointsLabels

		r.l.Debug("upserting pod in namespace",
			"namespace", namespace,
			"podKey", podKey.String(),
			"old labels", pod.lbls,
			"new labels", newPEP.lbls,
		)

		err = r.handlePodUpsert(ctx, newPEP)
		if err != nil {
			if errors.Is(err, ErrIdentityNotFound) {
				r.l.Debug("identity not yet created by cilium-operator for pod in namespace", "error", err, "podKey", podKey.String())
			} else {
				r.l.Error("failed to upsert pod", "error", err, "podKey", podKey.String())
			}
			errs = append(errs, errors.Wrapf(err, "failed to upsert pod %s", podKey.String()))
		}
	}

	return stderrors.Join(errs...)
}

func (r *endpointReconciler) ReconcilePod(ctx context.Context, podKey resource.Key, pod *slim_corev1.Pod) error {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	r.l.Debug("reconciling pod with lock", "namespace", podKey.Namespace, "pod", podKey.Name)
	return r.reconcilePod(ctx, podKey, pod)
}

func (r *endpointReconciler) reconcilePod(ctx context.Context, podKey resource.Key, pod *slim_corev1.Pod) error {
	if pod == nil || pod.DeletionTimestamp != nil {
		// the pod has been deleted
		if err := r.handlePodDelete(ctx, podKey); err != nil {
			return errors.Wrap(err, "failed to delete endpoint for deleted pod")
		}

		return nil
	}

	ipv4, ipv6 := podAddrs(pod)
	if (!ipv4.IsValid() && !ipv6.IsValid()) || pod.Status.HostIP == "" {
		r.l.Debug("pod missing an IP, skipping", "podKey", podKey.String())
		return nil
	}

	if r.cfg.WindowsOnlyEndpoints {
		isWindows, err := r.isWindowsNode(ctx, pod.Spec.NodeName)
		if err != nil {
			return errors.Wrap(err, "failed to determine node OS")
		}
		if !isWindows {
			r.l.Debug("pod is not on a Windows node, skipping", "podKey", podKey.String(), "node", pod.Spec.NodeName)
			return nil
		}
	}

	podLabels, err := r.ciliumEndpointsLabels(ctx, pod)
	if err != nil {
		return errors.Wrap(err, "failed to get pod labels")
	}
	newPEP := &PodEndpoint{
		key:    podKey,
		lbls:   podLabels,
		ipv4:   addrString(ipv4),
		ipv6:   addrString(ipv6),
		nodeIP: pod.Status.HostIP,
		// TODO: set to false if in follower mode
		processedAsLeader: true,
		uid:               pod.ObjectMeta.UID,
		podObj:            pod,
	}

	if err := r.handlePodUpsert(ctx, newPEP); err != nil {
		return errors.Wrap(err, "failed to upsert endpoint")
	}

	return nil
}

func (r *endpointReconciler) HandlePodDelete(ctx context.Context, n resource.Key) error {
	r.Mutex.Lock()
	defer r.Mutex.Unlock()
	r.l.Debug("handling pod delete with lock", "podKey", n.String())
	return r.handlePodDelete(ctx, n)
}

func (r *endpointReconciler) handlePodDelete(ctx context.Context, n resource.Key) error {
	pep, ok := r.store.GetToDeletePod(n)
	if !ok {
		// do not do anything if we have not processed the pod
		// let endpointgc delete the CiliumEndpoint as necessary
		r.l.Debug("pod not found in cache, skipping deletion", "podKey", n.String())
		return nil
	}

	r.l.Debug("handling pod delete", "podKey", n.String())

	// delete CEP even if we haven't processed the Pod (and incremented identity reference count)
	err := r.clientset.CiliumV2().CiliumEndpoints(n.Namespace).Delete(ctx, n.Name, metav1.DeleteOptions{})
	if err != nil && !k8serrors.IsNotFound(err) {
		r.l.Error("failed to delete CiliumEndpoint", "error", err, "podKey", n.String())
		return errors.Wrap(err, "failed to delete endpoint")
	}

	r.l.Debug("deleted CiliumEndpoint", "podKey", n.String())

	// Identity reference count must be modified after CiliumEndpoint is successfully deleted.
	// Otherwise, we could decrement reference multiple times if CiliumEndpoint deletion fails and we retry this method.
	r.identityManager.DecrementReference(ctx, pep.lbls)
	r.store.DeletePod(n)

	return nil
}

func (r *endpointReconciler) handlePodUpsert(ctx context.Context, newPEP *PodEndpoint) error { //nolint:gocyclo // This function is too complex and should be refactored
	r.l.Debug("handling pod upsert", "podKey", newPEP.key.String())

	oldPEP, inCache := r.store.GetPod(newPEP.key)
	inStore := false
	if inCache {
		r.l.Debug("PodEndpoint found in cache",
			"podKey", newPEP.key.String(),
			"pep", oldPEP,
		)
	} else {
		// this call will block until the store is synced with API Server
		store, err := r.ciliumEndpoints.Store(ctx)
		if err != nil {
			return errors.Wrap(err, "failed to get store")
		}

		key := resource.Key{Namespace: newPEP.key.Namespace, Name: newPEP.key.Name}
		oldCEP, ok, err := store.GetByKey(key)
		if err != nil {
			return errors.Wrap(err, "failed to get from CiliumEndpoint store")
		}

		inStore = ok

		if inStore {
			r.l.Debug("CiliumEndpoint found in store",
				"podKey", newPEP.key.String(),
				"ownerReferences", oldCEP.OwnerReferences,
				"endpointID", oldCEP.Status.ID,
				"identity", oldCEP.Status.Identity,
				"networking", oldCEP.Status.Networking,
			)

			oldIPv4, oldIPv6 := cepAddrs(oldCEP.Status.Networking)
			if oldIPv4 == "" && oldIPv6 == "" {
				// Patch rather than create: the CEP exists, so a create would fail with AlreadyExists.
				r.l.Warn("CiliumEndpoint has no valid IP address, repairing",
					"podKey", newPEP.key.String(),
					"cep", oldCEP,
				)
			}
			oldPEP = &PodEndpoint{
				key:        newPEP.key,
				endpointID: oldCEP.Status.ID,
				ipv4:       oldIPv4,
				ipv6:       oldIPv6,
			}
			if oldCEP.Status.Networking != nil {
				oldPEP.nodeIP = oldCEP.Status.Networking.NodeIP
			}

			if oldCEP.Status.Identity != nil {
				oldPEP.identityID = oldCEP.Status.Identity.ID
				oldPEP.lbls = labels.NewLabelsFromModel(oldCEP.Status.Identity.Labels)
			}
		}
	}

	if inCache || inStore {
		// patch existing CEP
		// specify initial IDs (might change)
		newPEP.endpointID = oldPEP.endpointID
		newPEP.identityID = oldPEP.identityID

		sameNetworking := newPEP.ipv4 == oldPEP.ipv4 && newPEP.ipv6 == oldPEP.ipv6 && newPEP.nodeIP == oldPEP.nodeIP
		equalLabels := newPEP.lbls.Equals(oldPEP.lbls)

		r.l.Debug("patching CiliumEndpoint",
			"podKey", newPEP.key.String(),
			"inCache", inCache,
			"sameNetworking", sameNetworking,
			"equalLabels", equalLabels,
			"oldLbls", oldPEP.lbls,
			"newLbls", newPEP.lbls,
		)

		// allocate new identity if labels have changed or if we haven't assigned an identity ID to this pod yet
		// TODO when implementing follower check if inCache or processedAsLeader
		shouldAllocateNewIdentity := !inCache || !equalLabels || newPEP.identityID == 0
		if shouldAllocateNewIdentity {
			r.l.Debug("creating new identity for pod",
				"podKey", newPEP.key.String(),
				"pep", oldPEP,
			)

			identityID, err := r.identityManager.GetIdentityAndIncrementReference(ctx, newPEP.lbls)
			if err != nil {
				return errors.Wrap(err, "failed to get identity ID for updated/uncached pod")
			}

			newPEP.identityID = identityID
		}

		sameIdentity := newPEP.identityID == oldPEP.identityID
		if sameNetworking && equalLabels && sameIdentity {
			// nothing to do. pod already has a CEP with the same networking, labels and identity
			r.l.Debug("pod already processed", "podKey", newPEP.key.String())
			r.store.AddPod(newPEP)
			return nil
		}

		if !sameNetworking {
			r.l.Debug("pod networking has changed", "podKey", newPEP.key.String())
			// change endpoint id since networking has changed
			// FIXME use endpoint allocator to get new endpoint ID
			newPEP.endpointID++
		}

		status := newPEP.endpointStatus()
		replaceCEPStatus := []k8s.JSONPatch{
			{
				OP:    "replace",
				Path:  "/status",
				Value: status,
			},
		}

		if !sameNetworking && useOwnerReferences {
			// Pod has changed, update ownerReferences.
			// This might be a pointless patch call (resulting in CEP not found)
			// since the CEP will be deleted when the original OwnerReference Pod is deleted from API Server.
			replaceCEPStatus = append(replaceCEPStatus, k8s.JSONPatch{
				OP:   "test",
				Path: "/metadata/ownerReferences",
				Value: []metav1.OwnerReference{
					{
						APIVersion: "v1",
						Kind:       "Pod",
						Name:       newPEP.key.Name,
						UID:        newPEP.uid,
					},
				},
			})
		}

		createStatusPatch, err := json.Marshal(replaceCEPStatus)
		if err != nil {
			r.l.Debug("marshalling status failed",
				"podKey", newPEP.key.String(),
				"pep", newPEP,
				"uid", newPEP.uid,
			)

			if shouldAllocateNewIdentity {
				// decrement reference for new identity
				r.l.Debug("marshal failed, decrementing reference for new identity", "podKey", newPEP.key.String())
				r.identityManager.DecrementReference(ctx, newPEP.lbls)
			}

			// TODO release newly allocated endpoint ID if networking not the same

			return errors.Wrap(err, "failed to marshal status patch")
		}

		_, err = r.clientset.CiliumV2().CiliumEndpoints(newPEP.key.Namespace).Patch(ctx, newPEP.key.Name, types.JSONPatchType, createStatusPatch, metav1.PatchOptions{})
		if (err == nil || k8serrors.IsNotFound(err)) && inCache && !equalLabels {
			// decrement reference for old identity
			// TODO when implementing follower check if processedAsLeader
			r.identityManager.DecrementReference(ctx, oldPEP.lbls)
		}

		if err == nil {
			// Update the pod in cache and return
			r.store.AddPod(newPEP)
			return nil
		}
		if shouldAllocateNewIdentity {
			// Decrement reference for new identity.
			// May end up incrementing reference count for this same identity again if we try to create the CEP below.
			// No downside to decrementing reference here and then incrementing again below (will not affect API Server).
			r.l.Debug("patch unsuccessful, decrementing reference for new identity", "podKey", newPEP.key.String())
			r.identityManager.DecrementReference(ctx, newPEP.lbls)
		}

		// TODO if networking changed, release newly allocated endpoint ID.
		// May end up getting another endpoint ID below if we try to create the CEP below.
		// No downside to this.

		if !k8serrors.IsNotFound(err) {
			r.l.Error("failed to patch CiliumEndpoint",
				"error", err,
				"podKey", newPEP.key.String(),
				"pep", newPEP,
				"uid", newPEP.uid,
			)

			return errors.Wrap(err, "failed to patch endpoint")
		}

		r.l.Debug("patch unsuccessful because CiliumEndpoint is not in API Server. now creating CiliumEndpoint",
			"podKey", newPEP.key.String())

		// Endpoint was not found, create it below.
		// Make sure the pod does not exist in the cache so that we don't try to patch it again (in case of a retry after a failure below).
		// The CEP should (eventually) not exist in the CEP store too since API Server says it does not exist.
		r.store.DeletePod(newPEP.key)
	}

	// create CEP
	// get new identity ID
	identityID, err := r.identityManager.GetIdentityAndIncrementReference(ctx, newPEP.lbls)
	if err != nil {
		return errors.Wrap(err, "failed to get identity ID for new pod")
	}

	newPEP.identityID = identityID
	// FIXME specify endpoint ID with allocator
	newPEP.endpointID = 1

	// create CiliumEndpoint
	newCEP := &ciliumv2.CiliumEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name:      newPEP.key.Name,
			Namespace: newPEP.key.Namespace,
		},
		Status: newPEP.endpointStatus(),
	}

	if useOwnerReferences {
		newCEP.ObjectMeta.OwnerReferences = []metav1.OwnerReference{
			{
				APIVersion: "v1",
				Kind:       "Pod",
				Name:       newPEP.key.Name,
				UID:        newPEP.uid,
			},
		}
	}

	_, err = r.clientset.CiliumV2().CiliumEndpoints(newPEP.key.Namespace).Create(ctx, newCEP, metav1.CreateOptions{})
	if err != nil {
		r.l.Error("failed to create CiliumEndpoint", "error", err, "podKey", newPEP.key.String())
		r.identityManager.DecrementReference(ctx, newPEP.lbls)
		// FIXME release newly allocated endpoint ID
		return errors.Wrap(err, "failed to create endpoint")
	}

	r.l.Debug("created CiliumEndpoint", "podKey", newPEP.key.String())
	r.store.AddPod(newPEP)
	return nil
}

func (r *endpointReconciler) reconcileNamespace(ctx context.Context, namespace *slim_corev1.Namespace) error {
	if namespace == nil {
		return nil
	}

	// check if namespace is being deleted
	if namespace.DeletionTimestamp != nil {
		return r.handleNamespaceDelete(ctx, namespace.GetName())
	}

	// check if namespace is in cache
	oldNs, ok := r.store.GetNamespace(namespace.GetName())
	if !ok {
		r.l.Debug("Adding new namespace to cache", "namespace", namespace.GetName())
		// if this is the first time we see this namespace, add it to cache
		// there might not be any pods in this namespace yet
		r.store.AddNamespace(namespace)
		return nil
	}

	if oldNs.GetResourceVersion() == namespace.GetResourceVersion() {
		r.l.Debug("Namespace already processed", "namespace", namespace.GetName())
		return nil
	}

	if reflect.DeepEqual(oldNs.Labels, namespace.Labels) {
		r.l.Debug("Namespace labels are the same", "namespace", namespace.GetName())
		return nil
	}

	r.l.Debug("Updating namespace in cache", "namespace", namespace.GetName())
	r.store.AddNamespace(namespace)

	// now get all pods and update them as well.
	// The new namespace must be cached first since pod labels are derived from the cached namespace.
	err := r.ReconcilePodsInNamespace(ctx, namespace.GetName())
	if err != nil {
		// restore the previous namespace so that a retry of this same event is not treated as already processed
		r.store.AddNamespace(oldNs)
		return errors.Wrap(err, "failed to reconcile pods in namespace "+namespace.GetName())
	}
	return nil
}

func (r *endpointReconciler) handleNamespaceDelete(_ context.Context, namespaceName string) error {
	_, ok := r.store.GetNamespace(namespaceName)
	if !ok {
		r.l.Debug("Adding new namespace to cache", "namespace", namespaceName)
		return nil
	}

	r.l.Debug("Deleting namespace from cache", "namespace", namespaceName)
	// Ignore deleting the pods for this NS, pod controller will eventually clean it up.
	// Once deleting all the pods in the namespace, delete the namespace
	r.store.DeleteNamespace(namespaceName)
	return nil
}

func (r *endpointReconciler) ciliumEndpointsLabels(ctx context.Context, pod *slim_corev1.Pod) (labels.Labels, error) {
	// Get namespace labels from cache
	ns, ok := r.store.GetNamespace(pod.Namespace)
	var err error
	if !ok {
		ns, err = r.ciliumSlimClientSet.CoreV1().Namespaces().Get(ctx, pod.Namespace, metav1.GetOptions{})
		if err != nil {
			r.l.Error("failed to get namespace",
				"error", err,
				"podKey", pod.Name,
				"ns", pod.Namespace,
			)
			return nil, errors.Wrap(err, "failed to get namespace")
		}
		r.store.AddNamespace(ns)
	}
	namedPorts, ciliumLabels := k8s.GetPodMetadata(slog.Default(), ns, pod)
	if r.cfg.ReuseOperatorIdentities {
		return r.operatorIdentityLabels(ctx, pod, namedPorts, ciliumLabels)
	}
	lbls := make(labels.Labels, len(ciliumLabels))
	for k, v := range ciliumLabels {
		lbls[k] = labels.Label{
			Key:    k,
			Value:  v,
			Source: labels.LabelSourceK8s,
		}
	}
	return lbls, nil
}

// operatorIdentityLabels returns the same identity key as cilium-operator's GetCIDKeyForPod, so the
// identity it created is found. A new pod gets generated named-port labels from its spec. A pod that
// already has an identity keeps that identity's named-port labels, which also covers identities created
// before cilium-operator added named-port labels.
func (r *endpointReconciler) operatorIdentityLabels(
	ctx context.Context,
	pod *slim_corev1.Pod,
	namedPorts ciliumtypes.NamedPortMap,
	ciliumLabels map[string]string,
) (labels.Labels, error) {
	lbls := labels.Map2Labels(ciliumLabels, labels.LabelSourceK8s)

	assignedID, err := r.assignedIdentityID(ctx, pod)
	if err != nil {
		return nil, err
	}
	if assignedID == 0 {
		for _, lbl := range k8s.NamedPortsIdentityLabels(namedPorts) {
			lbls[lbl.Key] = lbl
		}
	} else {
		assignedLabels, err := r.identityManager.LookupIdentityLabels(ctx, assignedID)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to get assigned identity %d", assignedID)
		}
		for _, lbl := range assignedLabels {
			if lbl.Source == labels.LabelSourceGenerated && ciliumio.IsNamedPortsIdentityLabelName(lbl.Key) {
				lbls[lbl.Key] = lbl
			}
		}
	}

	idLabels, _ := labelsfilter.Filter(lbls)
	return idLabels, nil
}

// assignedIdentityID returns the identity recorded for this pod instance, or 0 for a new pod.
// Like cilium-operator, an endpoint owned by a different pod UID is not this pod's.
func (r *endpointReconciler) assignedIdentityID(ctx context.Context, pod *slim_corev1.Pod) (int64, error) {
	key := resource.Key{Namespace: pod.Namespace, Name: pod.Name}
	if pep, ok := r.store.GetPod(key); ok {
		if pod.UID != "" && pep.uid != pod.UID {
			return 0, nil
		}
		if pep.identityID != 0 {
			return pep.identityID, nil
		}
	}

	store, err := r.ciliumEndpoints.Store(ctx)
	if err != nil {
		return 0, errors.Wrap(err, "failed to get CiliumEndpoint store")
	}
	cep, ok, err := store.GetByKey(key)
	if err != nil {
		return 0, errors.Wrap(err, "failed to get from CiliumEndpoint store")
	}
	if !ok || cep.Status.Identity == nil || cep.Status.Identity.ID == 0 {
		return 0, nil
	}
	for _, owner := range cep.OwnerReferences {
		if owner.Kind == "Pod" && pod.UID != "" && owner.UID != pod.UID {
			return 0, nil
		}
	}
	return cep.Status.Identity.ID, nil
}

// isWindowsNode reports whether the node runs Windows, based on the kubernetes.io/os node label.
// Callers must hold r.Mutex.
func (r *endpointReconciler) isWindowsNode(ctx context.Context, nodeName string) (bool, error) {
	if nodeName == "" {
		return false, nil
	}
	if isWindows, ok := r.windowsNodes[nodeName]; ok {
		return isWindows, nil
	}
	node, err := r.ciliumSlimClientSet.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return false, errors.Wrap(err, "failed to get node "+nodeName)
	}
	isWindows := node.Labels[corev1.LabelOSStable] == string(corev1.Windows)
	r.windowsNodes[nodeName] = isWindows
	return isWindows, nil
}

// podAddrs returns the Pod's first IPv4 and first IPv6 address from Status.PodIPs,
// falling back to Status.PodIP. A missing family is returned as the zero netip.Addr.
func podAddrs(pod *slim_corev1.Pod) (ipv4, ipv6 netip.Addr) {
	ips := make([]string, 0, len(pod.Status.PodIPs)+1)
	for _, ip := range pod.Status.PodIPs {
		ips = append(ips, ip.IP)
	}
	if len(ips) == 0 {
		ips = append(ips, pod.Status.PodIP)
	}
	for _, ip := range ips {
		addr, ok := parseAddr(ip)
		if !ok {
			continue
		}
		switch {
		case addr.Is4() && !ipv4.IsValid():
			ipv4 = addr
		case addr.Is6() && !ipv6.IsValid():
			ipv6 = addr
		}
	}
	return ipv4, ipv6
}

// addrString returns the address in Cilium's CiliumEndpoint format, or "" for the zero netip.Addr.
func addrString(addr netip.Addr) string {
	if !addr.IsValid() {
		return ""
	}
	return addr.String()
}

// parseAddr parses ip, rejecting zoned addresses and unmapping IPv4-mapped IPv6 addresses.
func parseAddr(ip string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Zone() != "" {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

// cepAddrs returns the first valid IPv4 and first valid IPv6 address of a CiliumEndpoint in
// canonical form. Addresses are slotted by their family rather than by field, since older
// writers stored an IPv6 primary pod IP in the IPV4 field.
func cepAddrs(networking *ciliumv2.EndpointNetworking) (ipv4, ipv6 string) {
	if networking == nil {
		return "", ""
	}
	var v4, v6 netip.Addr
	for _, pair := range networking.Addressing {
		if pair == nil {
			continue
		}
		for _, ip := range []string{pair.IPV4, pair.IPV6} {
			addr, ok := parseAddr(ip)
			if !ok {
				continue
			}
			switch {
			case addr.Is4() && !v4.IsValid():
				v4 = addr
			case addr.Is6() && !v6.IsValid():
				v6 = addr
			}
		}
	}
	return addrString(v4), addrString(v6)
}
