// Package webhook provides the validating admission webhook for
// OperatorPipeline resources.
//
// It enforces the same rule as the ValidatingAdmissionPolicy in the
// admissionpolicy package, so that OperatorPipeline writes are restricted to
// cluster administrators on clusters that do not serve the
// ValidatingAdmissionPolicy v1 API (OpenShift 4.16 and older). On newer
// clusters both mechanisms enforce the same rule.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/redhat-openshift-ecosystem/operator-certification-operator/internal/admissionpolicy"
)

// Path is the URL path the validating webhook is served on.
const Path = "/validate-certification-redhat-com-v1alpha1-operatorpipeline"

// +kubebuilder:webhook:path=/validate-certification-redhat-com-v1alpha1-operatorpipeline,mutating=false,failurePolicy=fail,sideEffects=None,groups=certification.redhat.com,resources=operatorpipelines,verbs=create;update;delete,versions=v1alpha1,name=voperatorpipeline.certification.redhat.com,admissionReviewVersions=v1,timeoutSeconds=10

// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// OperatorPipelineValidator admits OperatorPipeline writes from cluster
// administrators, metadata-only updates from the operator's controller, and
// deletions by the namespace controller while the namespace terminates.
type OperatorPipelineValidator struct {
	// Client creates SubjectAccessReviews and reads Namespaces.
	Client client.Client
	// PodNamespace is the namespace the operator runs in; it identifies the
	// controller's service account.
	PodNamespace string
	Log          logr.Logger
}

var _ admission.Handler = (*OperatorPipelineValidator)(nil)

// Handle implements admission.Handler.
func (v *OperatorPipelineValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	log := v.Log.WithValues("operation", req.Operation, "namespace", req.Namespace,
		"name", req.Name, "user", req.UserInfo.Username)

	switch req.Operation {
	case admissionv1.Create, admissionv1.Update, admissionv1.Delete:
	default:
		return admission.Allowed("")
	}

	if allowed, err := v.exempt(ctx, req); err != nil {
		log.Error(err, "evaluating exemptions")
		return admission.Errored(http.StatusInternalServerError, err)
	} else if allowed {
		return admission.Allowed("")
	}

	admin, err := v.isClusterAdmin(ctx, req.UserInfo)
	if err != nil {
		log.Error(err, "checking cluster administrative privileges")
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if admin {
		return admission.Allowed("")
	}

	log.Info("denied OperatorPipeline write")
	return admission.Denied(admissionpolicy.DenialMessage)
}

// exempt reports whether the request matches one of the two non-admin
// exemptions of the admission policy.
func (v *OperatorPipelineValidator) exempt(ctx context.Context, req admission.Request) (bool, error) {
	controllerUser := fmt.Sprintf("system:serviceaccount:%s:%s", v.PodNamespace, admissionpolicy.ControllerSAName)

	switch {
	case req.Operation == admissionv1.Update && req.UserInfo.Username == controllerUser:
		return specUnchanged(req.Object.Raw, req.OldObject.Raw)

	case req.Operation == admissionv1.Delete && req.UserInfo.Username == admissionpolicy.NamespaceControllerUser:
		ns := &corev1.Namespace{}
		if err := v.Client.Get(ctx, client.ObjectKey{Name: req.Namespace}, ns); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		return ns.DeletionTimestamp != nil, nil
	}
	return false, nil
}

// specUnchanged compares the raw spec of both objects. The comparison uses the
// JSON as stored rather than the Go types, so fields that the types would drop
// (empty omitempty values) or add (an absent spec) are not treated as equal.
// A spec that is added or removed counts as a change.
func specUnchanged(newRaw, oldRaw []byte) (bool, error) {
	newSpec, newHas, err := rawSpec(newRaw)
	if err != nil {
		return false, err
	}
	oldSpec, oldHas, err := rawSpec(oldRaw)
	if err != nil {
		return false, err
	}
	if newHas != oldHas {
		return false, nil
	}
	return !newHas || reflect.DeepEqual(newSpec, oldSpec), nil
}

func rawSpec(raw []byte) (interface{}, bool, error) {
	if len(raw) == 0 {
		return nil, false, fmt.Errorf("admission request is missing an object")
	}
	obj := map[string]interface{}{}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false, fmt.Errorf("decoding object: %w", err)
	}
	spec, ok := obj["spec"]
	return spec, ok, nil
}

// isClusterAdmin mirrors the admission policy's authorizer check: the
// requester must be able to create ClusterRoleBindings and bind the
// cluster-admin ClusterRole.
func (v *OperatorPipelineValidator) isClusterAdmin(ctx context.Context, user authenticationv1.UserInfo) (bool, error) {
	checks := []authorizationv1.ResourceAttributes{
		{Group: "rbac.authorization.k8s.io", Resource: "clusterrolebindings", Verb: "create"},
		{Group: "rbac.authorization.k8s.io", Resource: "clusterroles", Name: "cluster-admin", Verb: "bind"},
	}
	for i := range checks {
		allowed, err := v.allowed(ctx, user, &checks[i])
		if err != nil || !allowed {
			return false, err
		}
	}
	return true, nil
}

func (v *OperatorPipelineValidator) allowed(ctx context.Context, user authenticationv1.UserInfo,
	attrs *authorizationv1.ResourceAttributes,
) (bool, error) {
	extra := make(map[string]authorizationv1.ExtraValue, len(user.Extra))
	for k, val := range user.Extra {
		extra[k] = authorizationv1.ExtraValue(val)
	}
	sar := &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User:               user.Username,
			UID:                user.UID,
			Groups:             user.Groups,
			Extra:              extra,
			ResourceAttributes: attrs,
		},
	}
	if err := v.Client.Create(ctx, sar); err != nil {
		return false, fmt.Errorf("creating SubjectAccessReview for %s %s: %w", attrs.Verb, attrs.Resource, err)
	}
	return sar.Status.Allowed, nil
}
