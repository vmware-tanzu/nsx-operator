/* Copyright © 2026 VMware, Inc. All Rights Reserved.
   SPDX-License-Identifier: Apache-2.0 */

package serviceendpoint

import (
	"context"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/vmware-tanzu/nsx-operator/pkg/apis/vpc/v1alpha1"
	"github.com/vmware-tanzu/nsx-operator/pkg/nsx/services/serviceendpoint"
)

// +kubebuilder:webhook:path=/validate-crd-nsx-vmware-com-v1alpha1-serviceendpoint,mutating=false,failurePolicy=fail,sideEffects=None,groups=crd.nsx.vmware.com,resources=serviceendpoints,verbs=delete,versions=v1alpha1,name=serviceendpoint.validating.crd.nsx.vmware.com,admissionReviewVersions=v1

// VPCEndpointUsageChecker reports whether any NSX VpcEndpoint references the given ServiceEndpoint path.
type VPCEndpointUsageChecker interface {
	IsServiceEndpointUsed(serviceEndpointPath string) bool
}

// ServiceEndpointValidator rejects deletion of a ServiceEndpoint that is still referenced by VPCEndpoints.
type ServiceEndpointValidator struct {
	Client             client.Client
	Service            *serviceendpoint.ServiceEndpointService
	VPCEndpointService VPCEndpointUsageChecker
	decoder            admission.Decoder
}

func (v *ServiceEndpointValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	se := &v1alpha1.ServiceEndpoint{}
	if err := v.decoder.DecodeRaw(req.OldObject, se); err != nil {
		log.Error(err, "Failed to decode ServiceEndpoint", "ServiceEndpoint", req.Namespace+"/"+req.Name)
		return admission.Errored(http.StatusBadRequest, err)
	}

	// Allow namespace teardown.
	ns := &corev1.Namespace{}
	if err := v.Client.Get(ctx, types.NamespacedName{Name: req.Namespace}, ns); err != nil {
		if !apierrors.IsNotFound(err) {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		return admission.Allowed("")
	}
	if !ns.DeletionTimestamp.IsZero() {
		return admission.Allowed("")
	}

	path, err := v.Service.GetPath(se.UID)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if path != "" && v.VPCEndpointService.IsServiceEndpointUsed(path) {
		return admission.Denied(fmt.Sprintf("ServiceEndpoint %s/%s is used by VPCEndpoint(s)", se.Namespace, se.Name))
	}
	return admission.Allowed("")
}
