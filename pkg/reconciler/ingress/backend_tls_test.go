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
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	kubefake "k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"
	"sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"

	"knative.dev/net-gateway-api/pkg/reconciler/ingress/config"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/resources"
	reconcilertesting "knative.dev/net-gateway-api/pkg/reconciler/testing"
	"knative.dev/net-gateway-api/pkg/status"
	"knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	networkcfg "knative.dev/networking/pkg/config"
	netingress "knative.dev/networking/pkg/ingress"
	"knative.dev/pkg/controller"
)

func tlsIngress(service string) *v1alpha1.Ingress {
	i := ing(withBasicSpec, withGatewayAPIClass)
	i.UID = "route-uid"
	split := &i.Spec.Rules[0].HTTP.Paths[0].Splits[0]
	split.ServiceName = service
	split.ServicePort = intstr.FromInt(networking.ServiceHTTPSPort)
	split.AppendHeaders = map[string]string{
		"Knative-Serving-Revision":  service,
		"Knative-Serving-Namespace": i.Namespace,
	}
	return i
}

func tlsContext(t *testing.T) context.Context {
	t.Helper()
	cfg := defaultConfig.DeepCopy()
	cfg.Network.SystemInternalTLS = networkcfg.EncryptionEnabled
	ctx := controller.WithEventRecorder(t.Context(), record.NewFakeRecorder(10))
	return config.ToContext(ctx, cfg)
}

func testBackendTrust(kube kubernetes.Interface, listers *reconcilertesting.Listers) backendTrust {
	return backendTrust{
		client: kube.CoreV1(),
		copies: corelisters.NewConfigMapLister(listers.IndexerFor(&corev1.ConfigMap{})),
		bundle: func() string { return "ca-bundle" },
	}
}

func tlsReconciler(objects ...runtime.Object) (*Reconciler, *fake.Clientset) {
	listers := reconcilertesting.NewListers(objects)
	client := fake.NewSimpleClientset(listers.GetGatewayAPIObjects()...)
	kube := kubefake.NewSimpleClientset(listers.GetKubeObjects()...)
	return &Reconciler{
		statusManager: &fakeStatusManager{
			FakeIsProbeActive: func(types.NamespacedName) (status.ProbeState, bool) {
				return status.ProbeState{}, false
			},
			FakeDoProbes: func(context.Context, status.Backends) (status.ProbeState, error) {
				return status.ProbeState{Ready: true}, nil
			},
		},
		gwapiclient:            client,
		trust:                  testBackendTrust(kube, &listers),
		httprouteLister:        listers.GetHTTPRouteLister(),
		backendTLSPolicyLister: listers.GetBackendTLSPolicyLister(),
	}, client
}

func reconcileTLSIngress(t *testing.T, ctx context.Context, ing *v1alpha1.Ingress, objects ...runtime.Object) []clienttesting.Action {
	t.Helper()
	c, client := tlsReconciler(objects...)
	if err := c.ReconcileKind(ctx, ing.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	return client.Actions()
}

func assertActions(t *testing.T, actions []clienttesting.Action, want ...string) {
	t.Helper()
	got := make([]string, len(actions))
	for i, action := range actions {
		got[i] = action.GetVerb() + " " + action.GetResource().Resource
	}
	if !slices.Equal(got, want) {
		t.Fatalf("client actions = %q, want %q", got, want)
	}
}

func TestReconcileBackendTLS(t *testing.T) {
	ctx := tlsContext(t)
	i := tlsIngress("rev-a")
	other := tlsIngress("rev-b").Spec.Rules[0]
	other.Visibility = v1alpha1.IngressVisibilityClusterLocal
	other.Hosts = []string{"internal.example.org"}
	i.Spec.Rules = append(i.Spec.Rules, other)

	// Both policies must precede either HTTPRoute, even with duplicate probe paths.
	actions := reconcileTLSIngress(t, ctx, i)
	assertActions(t, actions, "create backendtlspolicies", "create backendtlspolicies", "create httproutes", "create httproutes")
	for index, name := range []string{"rev-a", "rev-b"} {
		policy := actions[index].(clienttesting.CreateAction).GetObject().(*gatewayapi.BackendTLSPolicy)
		if policy.Namespace != i.Namespace || !hasIngressOwner(policy, i) || !managedBackendTLSPolicy(policy) {
			t.Errorf("unexpected policy metadata: %+v", policy.ObjectMeta)
		}
		want := gatewayapi.BackendTLSPolicySpec{
			TargetRefs: []gatewayapi.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayapi.LocalPolicyTargetReference{Kind: "Service", Name: gatewayapi.ObjectName(name)},
				SectionName:                ptr.To[gatewayapi.SectionName]("https"),
			}},
			Validation: gatewayapi.BackendTLSPolicyValidation{
				Hostname:          "data-plane.knative.dev",
				CACertificateRefs: []gatewayapi.LocalObjectReference{{Kind: "ConfigMap", Name: backendCAName}},
			},
		}
		if diff := cmp.Diff(want, policy.Spec); diff != "" {
			t.Errorf("BackendTLSPolicy (-want +got): %s", diff)
		}
	}
}

func TestSkipBackendTLS(t *testing.T) {
	for _, name := range []string{"disabled", "HTTP", "other HTTPS service"} {
		t.Run(name, func(t *testing.T) {
			ctx := tlsContext(t)
			i := tlsIngress("rev")
			split := &i.Spec.Rules[0].HTTP.Paths[0].Splits[0]
			switch name {
			case "disabled":
				config.FromContext(ctx).Network.SystemInternalTLS = networkcfg.EncryptionDisabled
			case "HTTP":
				split.ServicePort = intstr.FromInt(80)
			case "other HTTPS service":
				split.AppendHeaders = nil
			}
			assertActions(t, reconcileTLSIngress(t, ctx, i), "create httproutes")
		})
	}
}

func TestBackendTLSDisabledDuringRollback(t *testing.T) {
	ctx := tlsContext(t)
	config.FromContext(ctx).Network.SystemInternalTLS = networkcfg.EncryptionDisabled
	i := tlsIngress("rev")
	policy := resources.MakeBackendTLSPolicy(i, "rev", backendCAName)
	assertActions(t, reconcileTLSIngress(t, ctx, i, policy), "create httproutes")

	deleting := policy.DeepCopy()
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	assertActions(t, reconcileTLSIngress(t, ctx, i, deleting), "create httproutes")

	i.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(networking.ServiceHTTPPort)
	assertActions(t, reconcileTLSIngress(t, ctx, i, policy), "create httproutes")

	ready := httpRoute(t, i.DeepCopy(), httpRouteReady)
	assertActions(t, reconcileTLSIngress(t, ctx, i, policy, ready), "delete backendtlspolicies")
}

func TestRollbackProbesHTTPWithoutWaitingForClosedTLSPort(t *testing.T) {
	ctx := tlsContext(t)
	config.FromContext(ctx).Network.SystemInternalTLS = networkcfg.EncryptionDisabled
	i := tlsIngress("rev")
	policy := resources.MakeBackendTLSPolicy(i, "rev", backendCAName)
	current := httpRoute(t, i.DeepCopy(), httpRouteReady)
	i.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(networking.ServiceHTTPPort)
	c, client := tlsReconciler(policy, current)
	c.statusManager.(*fakeStatusManager).FakeDoProbes = func(context.Context, status.Backends) (status.ProbeState, error) {
		return status.ProbeState{Ready: false}, nil
	}
	if err := c.ReconcileKind(ctx, i.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	assertActions(t, client.Actions(), "update httproutes")
	updated := client.Actions()[0].(clienttesting.UpdateAction).GetObject().(*gatewayapi.HTTPRoute)
	for _, rule := range updated.Spec.Rules {
		for _, ref := range rule.BackendRefs {
			if port := ptr.Deref(ref.Port, 0); port != networking.ServiceHTTPPort {
				t.Fatalf("route still depends on port %d during rollback", port)
			}
		}
	}
	assertActions(t, reconcileTLSIngress(t, ctx, i, policy, updated), "delete backendtlspolicies")
}

func TestBackendTLSPolicySurvivesPendingRouteDeletion(t *testing.T) {
	ctx := tlsContext(t)
	i := tlsIngress("rev")
	policy := resources.MakeBackendTLSPolicy(i, "rev", backendCAName)
	current := httpRoute(t, i.DeepCopy(), httpRouteReady)
	tag := tlsIngress("tagged-rev")
	tag.Spec.Rules[0].Hosts = []string{"tag.example.com"}
	tagRoute := httpRoute(t, tag).(*gatewayapi.HTTPRoute)
	tagRoute.Finalizers = []string{"example.com/gateway"}
	tagPolicy := resources.MakeBackendTLSPolicy(i, "tagged-rev", backendCAName)

	actions := reconcileTLSIngress(t, ctx, i, current, policy, tagPolicy, tagRoute)
	assertActions(t, actions, "delete httproutes")

	tagRoute.DeletionTimestamp = ptr.To(metav1.Now())
	assertActions(t, reconcileTLSIngress(t, ctx, i, current, policy, tagPolicy, tagRoute))

	actions = reconcileTLSIngress(t, ctx, i, current, policy, tagPolicy)
	assertActions(t, actions, "delete backendtlspolicies")
	if name := actions[0].(clienttesting.DeleteAction).GetName(); name != tagPolicy.Name {
		t.Fatalf("deleted policy %q, want %q", name, tagPolicy.Name)
	}
}

func TestSharedBackendTLSPolicy(t *testing.T) {
	ctx := tlsContext(t)
	route := tlsIngress("rev")
	mapping := route.DeepCopy()
	mapping.Name, mapping.UID = "mapped", "mapped-uid"
	policy := resources.MakeBackendTLSPolicy(route, "rev", "original-ca")

	c, client := tlsReconciler(policy)
	if _, err := c.reconcileBackendTLS(ctx, mapping); err != nil {
		t.Fatal(err)
	}
	assertActions(t, client.Actions(), "update backendtlspolicies")
	updated := client.Actions()[0].(clienttesting.UpdateAction).GetObject().(*gatewayapi.BackendTLSPolicy)
	if len(policy.OwnerReferences) != 1 || updated.Spec.Validation.CACertificateRefs[0].Name != backendCAName {
		t.Fatal("expected CA update without mutating the cache")
	}
	var keys []types.NamespacedName
	enqueueIngressOwners(cache.DeletedFinalStateUnknown{Obj: updated}, func(key types.NamespacedName) {
		keys = append(keys, key)
	})
	if diff := cmp.Diff([]types.NamespacedName{{Namespace: "ns", Name: "name"}, {Namespace: "ns", Name: "mapped"}}, keys); diff != "" {
		t.Fatalf("owners to requeue (-want +got): %s", diff)
	}

	c, client = tlsReconciler(updated)
	if _, err := c.reconcileBackendTLS(ctx, mapping); err != nil || len(client.Actions()) != 0 {
		t.Fatalf("unexpected repeat reconciliation: %v, %v", err, client.Actions())
	}
	if err := c.releaseBackendTLSPolicy(ctx, route, updated); err != nil {
		t.Fatal(err)
	}
	assertActions(t, client.Actions(), "update backendtlspolicies")
	remaining := client.Actions()[0].(clienttesting.UpdateAction).GetObject().(*gatewayapi.BackendTLSPolicy)
	if len(remaining.OwnerReferences) != 1 || remaining.OwnerReferences[0].UID != mapping.UID {
		t.Errorf("lost the other owner: %v", remaining.OwnerReferences)
	}
}

func TestShareExistingBackendTLSPolicyWhileDisablingTLS(t *testing.T) {
	ctx := tlsContext(t)
	config.FromContext(ctx).Network.SystemInternalTLS = networkcfg.EncryptionDisabled
	route := tlsIngress("rev")
	policy := resources.MakeBackendTLSPolicy(route, "rev", "original-ca")
	mapping := route.DeepCopy()
	mapping.Name, mapping.UID = "mapped", "mapped-uid"

	actions := reconcileTLSIngress(t, ctx, mapping, policy)
	assertActions(t, actions, "update backendtlspolicies", "create httproutes")
	shared := actions[0].(clienttesting.UpdateAction).GetObject().(*gatewayapi.BackendTLSPolicy)
	if !hasIngressOwner(shared, route) || !hasIngressOwner(shared, mapping) {
		t.Fatalf("expected both owners: %v", shared.OwnerReferences)
	}
	if diff := cmp.Diff(policy.Spec, shared.Spec); diff != "" {
		t.Errorf("changed trust configuration while disabling TLS (-want +got): %s", diff)
	}
}

func TestExternalBackendTLS(t *testing.T) {
	ctx := tlsContext(t)
	for _, name := range []string{resources.BackendTLSPolicyName("rev"), "existing-policy"} {
		t.Run(name, func(t *testing.T) {
			i := tlsIngress("rev")
			external := resources.MakeBackendTLSPolicy(i, "rev", "other-ca")
			external.Name = name
			external.OwnerReferences = nil
			external.Labels = nil
			if name == "existing-policy" {
				external.Spec.TargetRefs[0].SectionName = nil
			}
			c, client := tlsReconciler(external)
			c.trust.bundle = func() string { t.Fatal("external policy should not need Knative trust"); return "" }
			if err := c.ReconcileKind(ctx, i); err != nil {
				t.Fatal(err)
			}
			assertActions(t, client.Actions(), "create httproutes")
		})
	}
}

func TestMixedBackendTLSOwnership(t *testing.T) {
	i := tlsIngress("external-rev")
	path := &i.Spec.Rules[0].HTTP.Paths[0]
	path.Splits = append(path.Splits, tlsIngress("managed-rev").Spec.Rules[0].HTTP.Paths[0].Splits[0])
	for j := range path.Splits {
		path.Splits[j].Percent = 50
	}
	external := resources.MakeBackendTLSPolicy(i, "external-rev", "external-ca")
	external.Name, external.Labels, external.OwnerReferences = "external-policy", nil, nil

	actions := reconcileTLSIngress(t, tlsContext(t), i, external)
	assertActions(t, actions, "create backendtlspolicies", "create httproutes")
	created := actions[0].(clienttesting.CreateAction).GetObject().(*gatewayapi.BackendTLSPolicy)
	if created.Spec.TargetRefs[0].Name != "managed-rev" {
		t.Fatal("created a duplicate policy for the externally managed Service")
	}
}

func TestBackendTLSNameConflictBlocksPublication(t *testing.T) {
	i := tlsIngress("rev")
	external := resources.MakeBackendTLSPolicy(i, "other-service", "other-ca")
	external.Name = resources.BackendTLSPolicyName("rev")
	external.OwnerReferences = nil
	c, client := tlsReconciler(external)
	if err := c.ReconcileKind(tlsContext(t), i); err == nil || len(client.Actions()) != 0 {
		t.Fatalf("expected conflict before any writes: %v, %v", err, client.Actions())
	}
}

func TestBackendTLSPolicyWriteRacePreservesReady(t *testing.T) {
	ctx := tlsContext(t)
	for _, tc := range []struct{ verb, reason string }{
		{"create", "AlreadyExists"},
		{"update", "Conflict"},
		{"update", "NotFound"},
		{"delete", "Conflict"},
	} {
		t.Run(tc.verb+"/"+tc.reason, func(t *testing.T) {
			verb := tc.verb
			i := tlsIngress("rev")
			makeItReady(i)
			var objects []runtime.Object
			if verb != "create" {
				objects = append(objects, resources.MakeBackendTLSPolicy(i, "rev", "old-ca"))
			}
			if verb == "delete" {
				i.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(networking.ServiceHTTPPort)
				objects = append(objects, httpRoute(t, i.DeepCopy(), httpRouteReady))
			}
			c, client := tlsReconciler(objects...)
			client.PrependReactor(verb, "backendtlspolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
				resource := a.GetResource().GroupResource()
				name := resources.BackendTLSPolicyName("rev")
				switch tc.reason {
				case "AlreadyExists":
					return true, nil, apierrs.NewAlreadyExists(resource, name)
				case "NotFound":
					return true, nil, apierrs.NewNotFound(resource, name)
				}
				return true, nil, apierrs.NewConflict(resource, name, nil)
			})
			err := c.ReconcileKind(ctx, i)
			if requeue, _ := controller.IsRequeueKey(err); !requeue || !i.IsReady() {
				t.Fatalf("expected a retry without losing readiness, got %v, status %+v", err, i.Status)
			}
		})
	}
}

func TestBackendTLSPolicySurvivesProbeTransition(t *testing.T) {
	ctx := tlsContext(t)
	previous, next := tlsIngress("rev-a"), tlsIngress("rev-b")
	old := resources.MakeBackendTLSPolicy(previous, "rev-a", backendCAName)
	old.ResourceVersion, old.UID = "42", "old-policy"
	current := httpRoute(t, previous, httpRouteReady)
	hash, err := netingress.InsertProbe(next.DeepCopy())
	if err != nil {
		t.Fatal(err)
	}

	reconcile := func(version string, objects ...runtime.Object) []clienttesting.Action {
		t.Helper()
		c, client := tlsReconciler(objects...)
		c.statusManager = &fakeStatusManager{
			FakeIsProbeActive: func(types.NamespacedName) (status.ProbeState, bool) {
				return status.ProbeState{Version: version, Ready: version != ""}, version != ""
			},
			FakeDoProbes: func(_ context.Context, backends status.Backends) (status.ProbeState, error) {
				paths := backends.BackendTLSPaths
				prefix := "/.well-known/knative/revision/" + next.Namespace + "/"
				if len(paths) == 0 || paths.Has(prefix+"rev-a") {
					t.Fatalf("only the desired Revision needs strict TLS probes, got %v", paths)
				}
				if (version == "" || version == "ep-"+hash) && !paths.Has(prefix+"rev-b") {
					t.Fatalf("missing TLS probe for the new endpoint: %v", paths)
				}
				// The final route update still needs a successful probe.
				return status.ProbeState{Ready: version != "tr-"+hash}, nil
			},
		}
		if err := c.ReconcileKind(ctx, next.DeepCopy()); err != nil {
			t.Fatalf("probe %q: %v", version, err)
		}
		return client.Actions()
	}

	actions := reconcile("", old, current)
	assertActions(t, actions, "create backendtlspolicies", "update httproutes")
	newPolicy := actions[0].(clienttesting.CreateAction).GetObject()
	endpointRoute := actions[1].(clienttesting.UpdateAction).GetObject()

	actions = reconcile("ep-"+hash, old, newPolicy, endpointRoute)
	assertActions(t, actions, "update httproutes")
	transitionRoute := actions[0].(clienttesting.UpdateAction).GetObject()

	actions = reconcile("tr-"+hash, old, newPolicy, transitionRoute)
	assertActions(t, actions, "update httproutes")
	finalRoute := actions[0].(clienttesting.UpdateAction).GetObject()

	actions = reconcile(hash, old, newPolicy, finalRoute)
	assertActions(t, actions, "delete backendtlspolicies")
	deletion := actions[0].(clienttesting.DeleteAction)
	pre := deletion.GetDeleteOptions().Preconditions
	if deletion.GetName() != old.Name || pre == nil || ptr.Deref(pre.UID, "") != old.UID || ptr.Deref(pre.ResourceVersion, "") != old.ResourceVersion {
		t.Errorf("unexpected delete: %+v", deletion)
	}
}
