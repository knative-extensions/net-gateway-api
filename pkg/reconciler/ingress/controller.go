/*
Copyright 2021 The Knative Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package ingress

import (
	"context"

	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"knative.dev/networking/pkg/apis/networking"
	ingressinformer "knative.dev/networking/pkg/client/injection/informers/networking/v1alpha1/ingress"
	ingressreconciler "knative.dev/networking/pkg/client/injection/reconciler/networking/v1alpha1/ingress"
	networkcfg "knative.dev/networking/pkg/config"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	endpointsinformer "knative.dev/pkg/client/injection/kube/informers/core/v1/endpoints"
	podinformer "knative.dev/pkg/client/injection/kube/informers/core/v1/pod"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/kmeta"
	"knative.dev/pkg/logging"
	"knative.dev/pkg/reconciler"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	gwapiclient "knative.dev/net-gateway-api/pkg/client/injection/client"
	backendtlspolicyinformer "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/backendtlspolicy"
	gatewayinformer "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/gateway"
	httprouteinformer "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/httproute"
	referencegrantinformer "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1beta1/referencegrant"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/config"
	"knative.dev/net-gateway-api/pkg/status"
)

const (
	// gatewayAPIIngressClassName is the class name to reconcile.
	gatewayAPIIngressClassName = "gateway-api.ingress.networking.knative.dev"
)

// NewController initializes the controller and is called by the generated code
// Registers eventhandlers to enqueue events
func NewController(
	ctx context.Context,
	cmw configmap.Watcher,
) *controller.Impl {
	logger := logging.FromContext(ctx)

	ingressInformer := ingressinformer.Get(ctx)
	policyInformer := backendtlspolicyinformer.Get(ctx)
	httprouteInformer := httprouteinformer.Get(ctx)
	referenceGrantInformer := referencegrantinformer.Get(ctx)
	gatewayInformer := gatewayinformer.Get(ctx)
	endpointsInformer := endpointsinformer.Get(ctx)
	podInformer := podinformer.Get(ctx)

	trust := ctx.Value(trustInformersKey{}).(trustInformers)
	c := &Reconciler{
		trust: backendTrust{
			client: kubeclient.Get(ctx).CoreV1(),
			copies: corelisters.NewConfigMapLister(trust.copies.GetIndexer()),
			bundle: trust.bundle,
		},
		gwapiclient:            gwapiclient.Get(ctx),
		backendTLSPolicyLister: policyInformer.Lister(),
		httprouteLister:        httprouteInformer.Lister(),
		referenceGrantLister:   referenceGrantInformer.Lister(),
		gatewayLister:          gatewayInformer.Lister(),
	}

	filterFunc := reconciler.AnnotationFilterFunc(networking.IngressClassAnnotationKey, gatewayAPIIngressClassName, false)

	impl := ingressreconciler.NewImpl(ctx, c, gatewayAPIIngressClassName, func(impl *controller.Impl) controller.Options {
		configsToResync := []interface{}{
			&networkcfg.Config{},
			&config.GatewayPlugin{},
		}
		resync := configmap.TypeFilter(configsToResync...)(func(string, interface{}) {
			impl.GlobalResync(ingressInformer.Informer())
		})
		configStore := config.NewStore(logging.WithLogger(ctx, logger.Named("config-store")), resync)
		configStore.WatchConfigs(cmw)
		return controller.Options{
			ConfigStore:       configStore,
			PromoteFilterFunc: filterFunc,
		}
	})

	logger.Info("Setting up Ingress event handlers")
	ingressHandler := cache.FilteringResourceEventHandler{
		FilterFunc: filterFunc,
		Handler:    controller.HandleAll(impl.Enqueue),
	}

	ingressInformer.Informer().AddEventHandler(ingressHandler)

	refreshTrust := controller.HandleAll(func(any) {
		impl.FilteredGlobalResync(filterFunc, ingressInformer.Informer())
	})
	trust.bundles.AddEventHandler(refreshTrust)
	trust.routingCert.AddEventHandler(refreshTrust)
	// Revisit former owners too. A dropped owner reference may need
	// restoring, or the Ingress may now be able to release its CA copy.
	ownerEvents := func(enqueue func(any)) cache.ResourceEventHandlerFuncs {
		return cache.ResourceEventHandlerFuncs{
			AddFunc:    enqueue,
			UpdateFunc: func(old, next any) { enqueue(old); enqueue(next) },
			DeleteFunc: enqueue,
		}
	}
	enqueueOwners := func(obj any) { enqueueIngressOwners(obj, impl.EnqueueKey) }
	trust.copies.AddEventHandler(ownerEvents(enqueueOwners))

	// External policies have no Ingress owner to enqueue on removal.
	enqueuePolicy := func(obj any) {
		meta, err := kmeta.DeletionHandlingAccessor(obj)
		if err != nil {
			return
		}
		policy, ok := meta.(*gatewayapi.BackendTLSPolicy)
		if !ok {
			return
		}
		if managedBackendTLSPolicy(policy) {
			enqueueOwners(policy)
			return
		}
		ingresses, err := ingressInformer.Lister().Ingresses(policy.Namespace).List(labels.Everything())
		if err != nil {
			logger.Errorw("Failed to list Ingresses for external policy", "error", err)
			return
		}
		for _, ing := range ingresses {
			if !filterFunc(ing) {
				continue
			}
			backends := revisionBackendsOnPort(ing.Namespace, networking.ServiceHTTPSPort, ing.Spec.Rules...)
			for _, target := range policy.Spec.TargetRefs {
				if target.Group == "" && target.Kind == "Service" && backends.Has(string(target.Name)) {
					impl.Enqueue(ing)
					break
				}
			}
		}
	}
	policyInformer.Informer().AddEventHandler(ownerEvents(enqueuePolicy))
	httprouteInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: filterFunc,
		Handler:    controller.HandleAll(impl.EnqueueControllerOf),
	})
	gatewayInformer.Informer().AddEventHandler(cache.FilteringResourceEventHandler{
		FilterFunc: filterFunc,
		Handler:    controller.HandleAll(impl.EnqueueControllerOf),
	})

	statusProber := status.NewProber(
		logger.Named("status-manager"),
		NewProbeTargetLister(logger, endpointsInformer.Lister(), gatewayInformer.Lister()),
		func(ing types.NamespacedName) {
			logger.Debugf("Ready callback triggered for ingress: %v", ing)
			impl.EnqueueKey(ing)
		})
	c.statusManager = statusProber
	statusProber.Start(ctx.Done())

	// Cancel probing when an Ingress is deleted
	ingressInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: statusProber.CancelIngressProbing,
	})

	// Make sure trackers are deleted once the observers are removed.
	ingressInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		DeleteFunc: impl.Tracker.OnDeletedObserver,
	})

	podInformer.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		// Cancel probing when a Pod is deleted
		DeleteFunc: statusProber.CancelPodProbing,
	})

	return impl
}
