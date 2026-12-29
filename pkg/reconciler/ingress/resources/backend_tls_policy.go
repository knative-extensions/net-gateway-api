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

package resources

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	gatewayapi "sigs.k8s.io/gateway-api/apis/v1"

	"knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/pkg/kmeta"
)

const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	PolicyManager  = "net-gateway-api"
)

// BackendTLSPolicyName is stable across all Ingresses using a Service.
func BackendTLSPolicyName(service string) string {
	return kmeta.ChildName(service, "-knative-tls")
}

// IngressOwner allows multiple Ingresses to share a backend's trust resources.
func IngressOwner(ing *v1alpha1.Ingress) metav1.OwnerReference {
	gvk := ing.GetGroupVersionKind()
	return metav1.OwnerReference{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind, Name: ing.Name, UID: ing.UID}
}

// MakeBackendTLSPolicy configures the HTTPS port shared by the Activator
// and Queue Proxy. Both present the same routing certificate DNS name.
func MakeBackendTLSPolicy(ing *v1alpha1.Ingress, service, caConfigMap string) *gatewayapi.BackendTLSPolicy {
	return &gatewayapi.BackendTLSPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:            BackendTLSPolicyName(service),
			Namespace:       ing.Namespace,
			Labels:          map[string]string{ManagedByLabel: PolicyManager},
			OwnerReferences: []metav1.OwnerReference{IngressOwner(ing)},
		},
		Spec: gatewayapi.BackendTLSPolicySpec{
			TargetRefs: []gatewayapi.LocalPolicyTargetReferenceWithSectionName{{
				LocalPolicyTargetReference: gatewayapi.LocalPolicyTargetReference{
					Kind: "Service", Name: gatewayapi.ObjectName(service),
				},
				SectionName: ptr.To[gatewayapi.SectionName](networking.ServicePortNameHTTPS),
			}},
			Validation: gatewayapi.BackendTLSPolicyValidation{
				Hostname: "data-plane.knative.dev",
				CACertificateRefs: []gatewayapi.LocalObjectReference{{
					Kind: "ConfigMap", Name: gatewayapi.ObjectName(caConfigMap),
				}},
			},
		},
	}
}
