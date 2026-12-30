/*
Copyright 2026 The Knative Authors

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
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	"knative.dev/net-gateway-api/pkg/reconciler/ingress/config"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/resources"
	"knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/kmeta"
)

// Serving sets both revision headers on its splits. Port 443 alone
// doesn't identify a backend that presents the Knative routing certificate.
func revisionBackendsOnPort(namespace string, port int, rules ...v1alpha1.IngressRule) sets.Set[string] {
	names := sets.New[string]()
	for _, rule := range rules {
		if rule.HTTP == nil {
			continue
		}
		for _, path := range rule.HTTP.Paths {
			for _, split := range path.Splits {
				if split.ServiceNamespace == namespace && split.ServicePort.IntValue() == port &&
					split.AppendHeaders["Knative-Serving-Revision"] == split.ServiceName &&
					split.AppendHeaders["Knative-Serving-Namespace"] == namespace {
					names.Insert(split.ServiceName)
				}
			}
		}
	}
	return names
}

// Serving may close the HTTPS listener before the Gateway switches to
// HTTP. When every new backend is the HTTP port of an existing Revision,
// probing the previous route can then block rollback indefinitely.
func isTLSRollback(namespace string, rule *v1alpha1.IngressRule, added, previous []backendToProbe) bool {
	if len(added) == 0 {
		return false
	}
	revisions := revisionBackendsOnPort(namespace, networking.ServiceHTTPPort, *rule)
	for _, backend := range added {
		id := backend.identity
		if id.port != networking.ServiceHTTPPort || !revisions.Has(string(id.name)) {
			return false
		}
		id.port = networking.ServiceHTTPSPort
		if !slices.ContainsFunc(previous, func(old backendToProbe) bool { return old.identity == id }) {
			return false
		}
	}
	return true
}

// A Route and its DomainMappings can refer to the same Service. Each Ingress
// gets a non-controlling owner reference on one shared policy, so deleting
// one Ingress cannot garbage-collect another Ingress's trust configuration.
func (c *Reconciler) reconcileBackendTLS(ctx context.Context, ing *v1alpha1.Ingress) (map[string]*gatewayapi.BackendTLSPolicy, error) {
	enabled := config.FromContext(ctx).Network.SystemInternalTLSEnabled()
	policies, err := c.backendTLSPolicyLister.BackendTLSPolicies(ing.Namespace).List(labels.Everything())
	if err != nil {
		return nil, err
	}
	backends := revisionBackendsOnPort(ing.Namespace, networking.ServiceHTTPSPort, ing.Spec.Rules...)
	current := make(map[string]*gatewayapi.BackendTLSPolicy)
	stale := make(map[string]*gatewayapi.BackendTLSPolicy)
	external := sets.New[string]()
	occupied := sets.New[string]()
	for _, policy := range policies {
		if managedBackendTLSPolicy(policy) {
			service := string(policy.Spec.TargetRefs[0].Name)
			if backends.Has(service) && policy.DeletionTimestamp == nil {
				current[service] = policy
			} else if policy.DeletionTimestamp == nil && hasIngressOwner(policy, ing) {
				stale[policy.Name] = policy
			} else if enabled && backends.Has(service) {
				return nil, controller.NewRequeueAfter(time.Second)
			}
			continue
		}
		if !enabled {
			continue
		}
		occupied.Insert(policy.Name)
		// An administrator can already manage trust for the whole Service
		// or just its HTTPS port. Never adopt or compete with that policy.
		for _, target := range policy.Spec.TargetRefs {
			service := string(target.Name)
			if backends.Has(service) && target.Group == "" && target.Kind == "Service" &&
				(target.SectionName == nil || *target.SectionName == networking.ServicePortNameHTTPS) {
				if policy.DeletionTimestamp != nil {
					return nil, controller.NewRequeueAfter(time.Second)
				}
				external.Insert(service)
			}
		}
	}
	for service := range external {
		if current[service] != nil {
			return nil, fmt.Errorf("both managed and external BackendTLSPolicies target Service %s/%s", ing.Namespace, service)
		}
		backends.Delete(service)
	}
	for service := range backends {
		if name := resources.BackendTLSPolicyName(service); occupied.Has(name) {
			return nil, fmt.Errorf("BackendTLSPolicy %s/%s is managed externally", ing.Namespace, name)
		}
	}
	// Keep the namespace copy until deletion of the last managed policy
	// has been observed. Rollback to HTTP must not require a new CA.
	if (enabled && len(backends) > 0) || len(current) > 0 {
		if err := c.trust.ensure(ctx, ing, enabled); err != nil {
			return nil, fmt.Errorf("reconcile backend CA: %w", err)
		}
	} else if len(stale) == 0 {
		if err := c.trust.release(ctx, ing); err != nil {
			return nil, fmt.Errorf("release backend CA: %w", err)
		}
	}

	client := c.gwapiclient.GatewayV1().BackendTLSPolicies(ing.Namespace)
	for _, service := range sets.List(backends) {
		desired := resources.MakeBackendTLSPolicy(ing, service, backendCAName)
		existing := current[service]
		if existing == nil {
			if !enabled {
				continue
			}
			if _, err := client.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
				return nil, fmt.Errorf("create BackendTLSPolicy %s: %w", desired.Name, err)
			}
			continue
		}

		owned := hasIngressOwner(existing, ing)
		specChanged := enabled && !equality.Semantic.DeepEqual(existing.Spec, desired.Spec)
		if owned && !specChanged {
			continue
		}
		updated := existing.DeepCopy()
		if specChanged {
			updated.Spec = desired.Spec
		}
		if !owned {
			updated.OwnerReferences = append(updated.OwnerReferences, desired.OwnerReferences...)
		}
		if _, err := client.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return nil, fmt.Errorf("update BackendTLSPolicy %s: %w", desired.Name, err)
		}
	}
	return stale, nil
}

func backendTLSPolicyWriteError(err error) error {
	// Another Ingress may have acquired or released the shared resource.
	// Wait for the informer to catch up without changing readiness.
	if apierrs.IsAlreadyExists(err) || apierrs.IsConflict(err) || apierrs.IsNotFound(err) {
		return controller.NewRequeueAfter(time.Second)
	}
	return err
}

func (id backendIdentity) isLocalHTTPSService(namespace string) bool {
	return id.group == "" && id.kind == "Service" && id.namespace == namespace && id.port == networking.ServiceHTTPSPort
}

// During a rollout the installed route also probes previous backends.
// A 500 from a deleted Service must not block the switch to its replacement.
func backendTLSProbePaths(route *gatewayapi.HTTPRoute, desired sets.Set[string]) sets.Set[string] {
	paths := sets.New[string]()
	for _, rule := range route.Spec.Rules {
		if !slices.ContainsFunc(rule.BackendRefs, func(ref gatewayapi.HTTPBackendRef) bool {
			id := identityForBackend(route.Namespace, ref)
			return id.isLocalHTTPSService(route.Namespace) && desired.Has(string(id.name))
		}) {
			continue
		}
		for _, match := range rule.Matches {
			if resources.IsProbeMatch(match) && match.Path != nil && match.Path.Value != nil {
				paths.Insert(*match.Path.Value)
			}
		}
	}
	return paths
}

func retainBackendTLSPolicies(stale map[string]*gatewayapi.BackendTLSPolicy, route *gatewayapi.HTTPRoute) {
	if len(stale) == 0 {
		return
	}
	for _, rule := range route.Spec.Rules {
		for _, ref := range rule.BackendRefs {
			id := identityForBackend(route.Namespace, ref)
			if id.isLocalHTTPSService(route.Namespace) {
				delete(stale, resources.BackendTLSPolicyName(string(id.name)))
			}
		}
	}
}

func (c *Reconciler) releaseBackendTLSPolicy(ctx context.Context, ing *v1alpha1.Ingress, policy *gatewayapi.BackendTLSPolicy) error {
	client := c.gwapiclient.GatewayV1().BackendTLSPolicies(ing.Namespace)
	if len(policy.OwnerReferences) > 1 {
		updated := policy.DeepCopy()
		removeIngressOwner(updated, ing)
		_, err := client.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	}

	// A different Ingress may have acquired this policy since the cache read.
	err := client.Delete(ctx, policy.Name, deleteOptions(policy))
	if apierrs.IsNotFound(err) {
		return nil
	}
	return err
}

func managedBackendTLSPolicy(policy *gatewayapi.BackendTLSPolicy) bool {
	refs := policy.Spec.TargetRefs
	if len(refs) != 1 || refs[0].Group != "" || refs[0].Kind != "Service" || policy.Name != resources.BackendTLSPolicyName(string(refs[0].Name)) {
		return false
	}
	return managedByIngresses(policy)
}

func managedByIngresses(obj metav1.Object) bool {
	if obj.GetLabels()[resources.ManagedByLabel] != resources.PolicyManager || len(obj.GetOwnerReferences()) == 0 {
		return false
	}
	for _, ref := range obj.GetOwnerReferences() {
		if !isIngressRef(ref) || ptr.Deref(ref.Controller, false) {
			return false
		}
	}
	return true
}

func isIngressRef(ref metav1.OwnerReference) bool {
	gvk := (&v1alpha1.Ingress{}).GetGroupVersionKind()
	return ref.APIVersion == gvk.GroupVersion().String() && ref.Kind == gvk.Kind
}

func hasIngressOwner(obj metav1.Object, ing *v1alpha1.Ingress) bool {
	return slices.ContainsFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.UID == ing.UID && ref.Name == ing.Name
	})
}

func enqueueIngressOwners(obj interface{}, enqueue func(types.NamespacedName)) {
	meta, err := kmeta.DeletionHandlingAccessor(obj)
	if err != nil || meta.GetLabels()[resources.ManagedByLabel] != resources.PolicyManager {
		return
	}
	for _, owner := range meta.GetOwnerReferences() {
		if isIngressRef(owner) {
			enqueue(types.NamespacedName{Namespace: meta.GetNamespace(), Name: owner.Name})
		}
	}
}
