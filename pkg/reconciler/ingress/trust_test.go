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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/util/cert"

	"knative.dev/net-gateway-api/pkg/reconciler/ingress/config"
	"knative.dev/net-gateway-api/pkg/reconciler/ingress/resources"
	"knative.dev/networking/pkg/apis/networking"
	networkcfg "knative.dev/networking/pkg/config"
	fakekube "knative.dev/pkg/client/injection/kube/client/fake"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/system"
)

func newTestCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "test CA"}, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := cert.EncodeCertificates(ca)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestSystemTrustRotation(t *testing.T) {
	ctx := tlsContext(t)
	ing := tlsIngress("rev")
	root, next, untrusted := newTestCA(t), newTestCA(t), newTestCA(t)
	bundle := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: system.Namespace(), Name: "trust",
			Labels: map[string]string{networking.TrustBundleLabelKey: ""},
		},
		Data: map[string]string{"arbitrary.pem": root + "trailing text", "invalid": "garbage"},
	}
	other := bundle.DeepCopy()
	other.Namespace = ing.Namespace
	other.Data["arbitrary.pem"] = untrusted
	unlabeled := other.DeepCopy()
	unlabeled.Namespace, unlabeled.Name, unlabeled.Labels = system.Namespace(), "unlabeled", nil
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: system.Namespace(), Name: networkcfg.ServingRoutingCertName},
		Data:       map[string][]byte{"ca.crt": []byte(root), corev1.TLSPrivateKeyKey: []byte("not public"), corev1.TLSCertKey: []byte(untrusted)},
	}
	ctx, kube := fakekube.With(ctx, bundle, other, unlabeled, secret)
	ctx, informers := withTrustInformers(ctx)
	ctx, cancel := context.WithCancel(ctx)
	done, err := controller.RunInformers(ctx.Done(), informers...)
	defer done()
	defer cancel()
	if err != nil {
		t.Fatal(err)
	}
	sources := ctx.Value(trustInformersKey{}).(trustInformers)
	c, gateway := tlsReconciler()
	c.trust = backendTrust{
		client: kube.CoreV1(),
		copies: corelisters.NewConfigMapLister(sources.copies.GetIndexer()),
		bundle: sources.bundle,
	}
	if got := sources.bundle(); got != root {
		t.Fatal("expected only the deduplicated system CA")
	}
	if err := c.ReconcileKind(ctx, ing.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	assertActions(t, gateway.Actions(), "create backendtlspolicies", "create httproutes")
	waitFor := func(match func() bool) {
		t.Helper()
		if err := wait.PollUntilContextTimeout(ctx, 5*time.Millisecond, 5*time.Second, true, func(context.Context) (bool, error) { return match(), nil }); err != nil {
			t.Fatal(err)
		}
	}
	waitForCopy := func(want string) {
		t.Helper()
		waitFor(func() bool {
			cm, err := c.trust.copies.ConfigMaps(ing.Namespace).Get(backendCAName)
			return err == nil && hasIngressOwner(cm, ing) && cm.Data["ca.crt"] == want && len(cm.BinaryData) == 0
		})
	}
	waitForCopy(root)
	kube.ClearActions()
	if err := c.trust.ensure(ctx, ing, true); err != nil {
		t.Fatal(err)
	}
	assertActions(t, kube.Actions())

	const invalidCert = "-----BEGIN CERTIFICATE-----\nAQID\n-----END CERTIFICATE-----\n"
	bundle.Data["arbitrary.pem"] = invalidCert + next + invalidCert
	if _, err := kube.CoreV1().ConfigMaps(system.Namespace()).Update(ctx, bundle, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return strings.Contains(sources.bundle(), next) })
	overlap := sources.bundle()
	if !strings.Contains(overlap, root) || len(overlap) != len(root)+len(next) {
		t.Fatal("expected both CA certificates during rotation")
	}
	if err := c.trust.ensure(ctx, ing, true); err != nil {
		t.Fatal(err)
	}
	waitForCopy(overlap)
	if err := kube.CoreV1().Secrets(system.Namespace()).Delete(ctx, secret.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return sources.bundle() == next })
	if err := c.trust.ensure(ctx, ing, true); err != nil {
		t.Fatal(err)
	}
	waitForCopy(next)
	if err := kube.CoreV1().ConfigMaps(system.Namespace()).Delete(ctx, bundle.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(func() bool { return sources.bundle() == "" })
	gateway.ClearActions()
	if err := c.ReconcileKind(ctx, ing.DeepCopy()); err == nil {
		t.Fatal("published a route without any trust anchors")
	}
	assertActions(t, gateway.Actions())
	waitForCopy("")
}

func TestSharedTrustLifecycle(t *testing.T) {
	ctx := tlsContext(t)
	first, second := tlsIngress("rev-a"), tlsIngress("rev-b")
	second.Name, second.UID = "second", "second-uid"
	c, _ := tlsReconciler()
	if _, err := c.reconcileBackendTLS(ctx, first); err != nil {
		t.Fatal(err)
	}
	read := func(c *Reconciler) *corev1.ConfigMap {
		t.Helper()
		cm, err := c.trust.client.ConfigMaps(first.Namespace).Get(ctx, backendCAName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return cm
	}
	c, _ = tlsReconciler(read(c))
	if _, err := c.reconcileBackendTLS(ctx, second); err != nil {
		t.Fatal(err)
	}
	shared := read(c)
	if !hasIngressOwner(shared, first) || !hasIngressOwner(shared, second) {
		t.Fatal("missing a shared CA owner")
	}
	// Disabling TLS switches the Ingress to HTTP before the previous
	// policy can be removed. No fresh CA should be required to drain it.
	config.FromContext(ctx).Network.SystemInternalTLS = networkcfg.EncryptionDisabled
	first.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(networking.ServiceHTTPPort)
	policy := resources.MakeBackendTLSPolicy(first, "rev-a", backendCAName)
	c, _ = tlsReconciler(shared, policy)
	c.trust.bundle = func() string { return "" }
	stale, err := c.reconcileBackendTLS(ctx, first)
	if err != nil || stale[policy.Name] == nil || !hasIngressOwner(read(c), first) {
		t.Fatalf("lost trust before the HTTPS route drained: %v", err)
	}
	c, _ = tlsReconciler(shared)
	if _, err := c.reconcileBackendTLS(ctx, first); err != nil {
		t.Fatal(err)
	}
	last := read(c)
	if !hasIngressOwner(last, second) || hasIngressOwner(last, first) || !maps.Equal(shared.Data, last.Data) {
		t.Fatal("lost the second Ingress's trust")
	}
	c, _ = tlsReconciler(last)
	second.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(networking.ServiceHTTPPort)
	if _, err := c.reconcileBackendTLS(ctx, second); err != nil {
		t.Fatal(err)
	}
	if _, err := c.trust.client.ConfigMaps(first.Namespace).Get(ctx, backendCAName, metav1.GetOptions{}); !apierrs.IsNotFound(err) {
		t.Fatalf("expected CA removal, got %v", err)
	}
}

func TestForeignTrustConfigMapBlocksPublication(t *testing.T) {
	ing := tlsIngress("rev")
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ing.Namespace, Name: backendCAName}, Data: map[string]string{"ca.crt": "external"}}
	c, gateway := tlsReconciler(other)
	if err := c.ReconcileKind(tlsContext(t), ing); err == nil {
		t.Fatal("accepted a foreign ConfigMap")
	}
	assertActions(t, gateway.Actions())
	got, err := c.trust.client.ConfigMaps(ing.Namespace).Get(t.Context(), backendCAName, metav1.GetOptions{})
	if err != nil || !maps.Equal(got.Data, other.Data) {
		t.Fatal("changed the external ConfigMap")
	}
}
