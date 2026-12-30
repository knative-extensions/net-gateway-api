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
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/util/sets"
	coreinformers "k8s.io/client-go/informers/core/v1"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/cert"

	"knative.dev/net-gateway-api/pkg/reconciler/ingress/resources"
	"knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	networkcfg "knative.dev/networking/pkg/config"
	kubeclient "knative.dev/pkg/client/injection/kube/client"
	"knative.dev/pkg/controller"
	"knative.dev/pkg/injection"
	"knative.dev/pkg/system"
)

const (
	backendCAName = "knative-gateway-api-ca"
	caBundleKey   = "ca.crt"
)

type trustInformers struct {
	bundles, routingCert, copies cache.SharedIndexInformer
}

type trustInformersKey struct{}

func init() {
	injection.Default.RegisterFilteredInformers(withTrustInformers)
}

// Only the system namespace supplies trusted CAs. In application namespaces
// watch just the named output, never arbitrary tenant-supplied bundles.
func withTrustInformers(ctx context.Context) (context.Context, []controller.Informer) {
	client := kubeclient.Get(ctx)
	ns := system.Namespace()
	sources := coreinformers.NewFilteredConfigMapInformer(client, ns, 0, nil, func(opts *metav1.ListOptions) {
		opts.LabelSelector = networking.TrustBundleLabelKey
	})
	routing := coreinformers.NewFilteredSecretInformer(client, ns, 0, nil, func(opts *metav1.ListOptions) {
		opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", networkcfg.ServingRoutingCertName).String()
	})
	// Do not retain the routing key, leaf certificate or Secret annotations.
	if err := routing.SetTransform(func(obj any) (any, error) {
		secret, ok := obj.(*corev1.Secret)
		if !ok {
			return obj, nil
		}
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secret.Name, Namespace: secret.Namespace, ResourceVersion: secret.ResourceVersion},
			Data:       map[string][]byte{caBundleKey: secret.Data[caBundleKey]},
		}, nil
	}); err != nil {
		panic(err)
	}
	copies := coreinformers.NewFilteredConfigMapInformer(client, metav1.NamespaceAll, 0, nil, func(opts *metav1.ListOptions) {
		opts.FieldSelector = fields.OneTermEqualSelector("metadata.name", backendCAName).String()
	})
	return context.WithValue(ctx, trustInformersKey{}, trustInformers{sources, routing, copies}), []controller.Informer{sources, routing, copies}
}

// Re-encode only public CA certificates. Multiple sources can contain the
// same root during rotation, and informer iteration order is unspecified.
func (i trustInformers) bundle() string {
	roots := sets.New[string]()
	add := func(data []byte) {
		// Match Serving's AppendCertsFromPEM: a malformed block must
		// not discard the other roots in the same bundle.
		for len(data) > 0 {
			block, rest := pem.Decode(data)
			if block == nil {
				break
			}
			data = rest
			if block.Type != cert.CertificateBlockType || len(block.Headers) != 0 {
				continue
			}
			if ca, err := x509.ParseCertificate(block.Bytes); err == nil && ca.IsCA {
				roots.Insert(string(pem.EncodeToMemory(block)))
			}
		}
	}
	for _, obj := range i.routingCert.GetStore().List() {
		add(obj.(*corev1.Secret).Data[caBundleKey])
	}
	for _, obj := range i.bundles.GetStore().List() {
		for _, data := range obj.(*corev1.ConfigMap).Data {
			add([]byte(data))
		}
	}
	return strings.Join(sets.List(roots), "")
}

type backendTrust struct {
	client coreclient.CoreV1Interface
	copies corelisters.ConfigMapLister
	bundle func() string
}

// A single copy per namespace serves all Revision Services. Ingress owners
// keep it alive until their last policy has gone, including rollout probes.
func (t *backendTrust) release(ctx context.Context, ing *v1alpha1.Ingress) error {
	cm, err := t.copies.ConfigMaps(ing.Namespace).Get(backendCAName)
	if err != nil && !apierrs.IsNotFound(err) {
		return err
	}
	client := t.client.ConfigMaps(ing.Namespace)
	if cm == nil || !managedByIngresses(cm) || !hasIngressOwner(cm, ing) {
		return nil
	}
	if len(cm.OwnerReferences) > 1 {
		updated := cm.DeepCopy()
		removeIngressOwner(updated, ing)
		_, err := client.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	}

	err = client.Delete(ctx, cm.Name, deleteOptions(cm))
	if apierrs.IsNotFound(err) {
		return nil
	}
	return err
}

func (t *backendTrust) ensure(ctx context.Context, ing *v1alpha1.Ingress, enabled bool) error {
	cm, err := t.copies.ConfigMaps(ing.Namespace).Get(backendCAName)
	if err != nil && !apierrs.IsNotFound(err) {
		return err
	}
	client := t.client.ConfigMaps(ing.Namespace)
	if cm != nil && (!managedByIngresses(cm) || cm.DeletionTimestamp != nil) {
		return fmt.Errorf("ConfigMap %s/%s is unavailable or managed externally", ing.Namespace, backendCAName)
	}

	if !enabled {
		// A second Ingress may pick up the existing HTTPS route during rollback.
		if cm == nil || hasIngressOwner(cm, ing) {
			return nil
		}
		updated := cm.DeepCopy()
		updated.OwnerReferences = append(updated.OwnerReferences, resources.IngressOwner(ing))
		_, err = client.Update(ctx, updated, metav1.UpdateOptions{})
		return err
	}
	bundle := t.bundle()
	if bundle == "" {
		// Withdraw the old CA if the administrator removed all trust anchors.
		if cm != nil && (len(cm.Data) != 0 || len(cm.BinaryData) != 0) {
			updated := cm.DeepCopy()
			updated.Data = nil
			updated.BinaryData = nil
			if _, err := client.Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
				return err
			}
		}
		return fmt.Errorf("no valid CA certificate in %s/%s or ConfigMaps labeled %s in %s",
			system.Namespace(), networkcfg.ServingRoutingCertName, networking.TrustBundleLabelKey, system.Namespace())
	}

	data := map[string]string{caBundleKey: bundle}
	if cm == nil {
		_, err := client.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace:       ing.Namespace,
				Name:            backendCAName,
				Labels:          map[string]string{resources.ManagedByLabel: resources.PolicyManager},
				OwnerReferences: []metav1.OwnerReference{resources.IngressOwner(ing)},
			},
			Data: data,
		}, metav1.CreateOptions{})
		return err
	}
	if hasIngressOwner(cm, ing) && maps.Equal(cm.Data, data) && len(cm.BinaryData) == 0 {
		return nil
	}
	updated := cm.DeepCopy()
	updated.Data = data
	updated.BinaryData = nil
	if !hasIngressOwner(cm, ing) {
		updated.OwnerReferences = append(updated.OwnerReferences, resources.IngressOwner(ing))
	}
	_, err = client.Update(ctx, updated, metav1.UpdateOptions{})
	return err
}

func removeIngressOwner(obj metav1.Object, ing *v1alpha1.Ingress) {
	obj.SetOwnerReferences(slices.DeleteFunc(obj.GetOwnerReferences(), func(ref metav1.OwnerReference) bool {
		return ref.UID == ing.UID
	}))
}

func deleteOptions(obj metav1.Object) metav1.DeleteOptions {
	uid, version := obj.GetUID(), obj.GetResourceVersion()
	return metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version}}
}
