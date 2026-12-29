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
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	fakegateway "knative.dev/net-gateway-api/pkg/client/injection/client/fake"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/config"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/resources"
	"knative.dev/networking/pkg/apis/networking"
	networkcfg "knative.dev/networking/pkg/config"
	fakekube "knative.dev/pkg/client/injection/kube/client/fake"
	"knative.dev/pkg/configmap"
	"knative.dev/pkg/injection"
	"knative.dev/pkg/system"

	_ "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/backendtlspolicy/fake"
	_ "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/gateway/fake"
	_ "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1/httproute/fake"
	_ "knative.dev/net-gateway-api/pkg/client/injection/informers/apis/v1beta1/referencegrant/fake"
	ingressinformer "knative.dev/networking/pkg/client/injection/informers/networking/v1alpha1/ingress/fake"
	_ "knative.dev/pkg/client/injection/kube/informers/core/v1/endpoints/fake"
	_ "knative.dev/pkg/client/injection/kube/informers/core/v1/pod/fake"

	. "knative.dev/pkg/reconciler/testing"
)

func init() {
	injection.Fake.RegisterFilteredInformers(withTrustInformers)
}

func TestBackendTrustEvents(t *testing.T) {
	ctx, cancel, informers := SetupFakeContextWithCancel(t)

	c := NewController(ctx, configmap.NewStaticWatcher(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: system.Namespace(),
			Name:      config.GatewayConfigName,
		},
	}, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: system.Namespace(),
			Name:      networkcfg.ConfigMapName,
		},
	}))

	queue := c.WorkQueue()
	defer queue.ShutDown()
	done, err := RunAndSyncInformers(ctx, informers...)
	defer done()
	defer cancel()
	if err != nil {
		t.Fatal(err)
	}

	// Preload the cache without sending Ingress events. Each key below must
	// come from a policy or CA event, not the initial Ingress reconciliation.
	i := tlsIngress("rev")
	other := tlsIngress("elsewhere")
	other.Name = "other"
	other.Annotations[networking.IngressClassAnnotationKey] = "another-ingress-class"
	store := ingressinformer.Get(ctx).Informer().GetStore()
	if err := store.Add(i); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(other); err != nil {
		t.Fatal(err)
	}

	expect := func(name string) {
		t.Helper()
		timer := time.AfterFunc(5*time.Second, queue.ShutDown)
		defer timer.Stop()
		key, shutdown := queue.Get()
		if shutdown {
			t.Fatalf("timed out waiting for Ingress %q", name)
		}
		queue.Done(key)
		if key != (types.NamespacedName{Namespace: i.Namespace, Name: name}) {
			t.Fatalf("got %v, want Ingress %q", key, name)
		}
	}

	policies := fakegateway.Get(ctx).GatewayV1().BackendTLSPolicies(i.Namespace)
	policy := resources.MakeBackendTLSPolicy(i, "rev", backendCAName)
	policy.OwnerReferences = nil
	policy.Labels = nil
	policy.Name = "external-policy"
	if _, err := policies.Create(ctx, policy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
	// Removing an external policy should resume automatic management.
	if err := policies.Delete(ctx, policy.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)

	managed := resources.MakeBackendTLSPolicy(i, "rev", backendCAName)
	if _, err := policies.Create(ctx, managed, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
	// Both the former and new owners need to reconcile their CA references.
	managed.OwnerReferences[0].Name = "mapping"
	managed.OwnerReferences[0].UID = "mapping-uid"
	if _, err := policies.Update(ctx, managed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
	expect("mapping")

	copies := fakekube.Get(ctx).CoreV1().ConfigMaps(i.Namespace)
	ca := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: i.Namespace, Name: backendCAName, Labels: managed.Labels,
		OwnerReferences: []metav1.OwnerReference{resources.IngressOwner(i)},
	}}
	if _, err := copies.Create(ctx, ca, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
	ca.OwnerReferences = managed.OwnerReferences
	if _, err := copies.Update(ctx, ca, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
	expect("mapping")

	source := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: system.Namespace(), Name: "rotating-ca", Labels: map[string]string{networking.TrustBundleLabelKey: "true"},
	}}
	if _, err := fakekube.Get(ctx).CoreV1().ConfigMaps(source.Namespace).Create(ctx, source, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expect(i.Name)
}
