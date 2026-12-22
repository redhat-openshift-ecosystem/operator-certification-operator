// Package admissionpolicy ensures a ValidatingAdmissionPolicy that restricts
// OperatorPipeline writes to cluster administrators.
//
// OperatorPipeline resources configure cluster-wide pipeline behavior, so on
// shared clusters they should only be written by cluster administrators. The
// policy denies writes from callers who cannot both create
// ClusterRoleBindings and bind the cluster-admin role, while still allowing
// this operator's controller to update resources it owns as long as the spec
// is unchanged, and the namespace controller to delete them when their
// namespace is being deleted.
//
// On clusters without the ValidatingAdmissionPolicy API (OpenShift < 4.17)
// the runnable is a graceful no-op that keeps retrying, so enforcement
// begins automatically when the cluster is upgraded. If an administrator
// already applied the policy manually, it is adopted and reconciled to the
// desired spec.
//
// The policy and binding are owned by the OperatorPipeline
// CustomResourceDefinition. OLM does not remove CRDs when the operator is
// uninstalled, so the policy keeps protecting OperatorPipeline resources for
// as long as they can exist, and garbage collection removes it together with
// the CRD.
package admissionpolicy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// PolicyName is the name of both the ValidatingAdmissionPolicy and its
	// binding.
	PolicyName = "restrict-operatorpipelines.certification.redhat.com"

	// ControllerSAName is the service account used by the controller-manager
	// deployment.
	ControllerSAName = "certification-operator-controller-manager"

	// NamespaceControllerUser is the identity the kube-controller-manager
	// namespace controller uses to delete the contents of a terminating
	// namespace.
	NamespaceControllerUser = "system:serviceaccount:kube-system:namespace-controller"

	// FallbackOperatorNamespace is the operator's own namespace for an
	// AllNamespaces install, used only when POD_NAMESPACE is not set. It is
	// unrelated to the namespaces OperatorPipeline resources are created in.
	FallbackOperatorNamespace = "openshift-operators"

	// CRDName is the OperatorPipeline CustomResourceDefinition that owns the
	// policy and binding.
	CRDName = "operatorpipelines.certification.redhat.com"

	// DenialMessage is returned by both the ValidatingAdmissionPolicy and the
	// validating webhook when an OperatorPipeline write is rejected.
	DenialMessage = "OperatorPipeline writes require cluster administrative privileges."
)

// ErrNotSupported indicates the cluster does not serve the
// admissionregistration.k8s.io/v1 ValidatingAdmissionPolicy API
// (OpenShift < 4.17).
var ErrNotSupported = errors.New("ValidatingAdmissionPolicy API not served by the cluster")

var vapGroupKind = schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch;create;update;patch
// The OwnerReferencesPermissionEnforcement admission plugin (enabled on
// OpenShift) only allows setting an ownerReference on objects the caller can
// delete, so delete is granted on the operator's own policy and binding only.
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=restrict-operatorpipelines.certification.redhat.com,verbs=delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,resourceNames=operatorpipelines.certification.redhat.com,verbs=get

// PodNamespace returns the namespace the operator is running in.
func PodNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return FallbackOperatorNamespace
}

// expression builds the CEL validation. The controller exemption uses the
// runtime namespace so the policy keeps working for installs outside
// openshift-operators. The controller may only change metadata: the spec must
// be unchanged, including staying absent. The namespace controller is exempt
// only while the namespace is terminating, so deleting a namespace that
// contains an OperatorPipeline is not blocked.
func expression(podNamespace string) string {
	return fmt.Sprintf(`(authorizer.group('rbac.authorization.k8s.io')`+
		`.resource('clusterrolebindings').check('create').allowed() &&`+
		` authorizer.group('rbac.authorization.k8s.io')`+
		`.resource('clusterroles').name('cluster-admin').check('bind').allowed())`+
		` || (request.operation == 'UPDATE' &&`+
		` request.userInfo.username == 'system:serviceaccount:%s:%s' &&`+
		` has(object.spec) == has(oldObject.spec) &&`+
		` (!has(object.spec) || object.spec == oldObject.spec))`+
		` || (request.operation == 'DELETE' &&`+
		` request.userInfo.username == '%s' &&`+
		` has(namespaceObject.metadata.deletionTimestamp))`,
		podNamespace, ControllerSAName, NamespaceControllerUser)
}

func desiredPolicy(podNamespace string) *admissionv1.ValidatingAdmissionPolicy {
	fail := admissionv1.Fail
	namespaced := admissionv1.NamespacedScope
	return &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name: PolicyName,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "operator-certification-operator",
			},
		},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{
					{
						RuleWithOperations: admissionv1.RuleWithOperations{
							Operations: []admissionv1.OperationType{
								admissionv1.Create, admissionv1.Update, admissionv1.Delete,
							},
							Rule: admissionv1.Rule{
								APIGroups:   []string{"certification.redhat.com"},
								APIVersions: []string{"*"},
								Resources:   []string{"operatorpipelines"},
								Scope:       &namespaced,
							},
						},
					},
				},
			},
			Validations: []admissionv1.Validation{
				{
					Expression: expression(podNamespace),
					Message:    DenialMessage,
				},
			},
		},
	}
}

func desiredBinding() *admissionv1.ValidatingAdmissionPolicyBinding {
	return &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name: PolicyName,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "operator-certification-operator",
			},
		},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        PolicyName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny, admissionv1.Audit},
		},
	}
}

// Supported reports whether the API server serves the v1
// ValidatingAdmissionPolicy API that Ensure writes. Clusters that only serve
// a pre-GA version (for example OpenShift 4.16 with TechPreviewNoUpgrade) are
// treated as unsupported.
func Supported(mapper meta.RESTMapper) bool {
	_, err := mapper.RESTMapping(vapGroupKind, admissionv1.SchemeGroupVersion.Version)
	return err == nil
}

// crdOwner returns the OperatorPipeline CRD's metadata. It reads through an
// uncached reader so that a single named get is enough, instead of a
// cluster-wide list/watch on CustomResourceDefinitions.
func crdOwner(ctx context.Context, reader client.Reader) (*metav1.PartialObjectMetadata, error) {
	crd := &metav1.PartialObjectMetadata{}
	crd.SetGroupVersionKind(crdGVK)
	if err := reader.Get(ctx, client.ObjectKey{Name: CRDName}, crd); err != nil {
		return nil, err
	}
	return crd, nil
}

func setOwner(obj client.Object, owner *metav1.PartialObjectMetadata, cl client.Client) error {
	if owner == nil {
		return nil
	}
	return controllerutil.SetOwnerReference(owner, obj, cl.Scheme())
}

func ensurePolicy(ctx context.Context, cl client.Client, podNamespace string, owner *metav1.PartialObjectMetadata) error {
	policy := desiredPolicy(podNamespace)
	_, err := controllerutil.CreateOrUpdate(ctx, cl, policy, func() error {
		policy.Spec = desiredPolicy(podNamespace).Spec
		if policy.Labels == nil {
			policy.Labels = map[string]string{}
		}
		policy.Labels["app.kubernetes.io/managed-by"] = "operator-certification-operator"
		return setOwner(policy, owner, cl)
	})
	return err
}

func ensureBinding(ctx context.Context, cl client.Client, owner *metav1.PartialObjectMetadata) error {
	binding := desiredBinding()
	_, err := controllerutil.CreateOrUpdate(ctx, cl, binding, func() error {
		binding.Spec = desiredBinding().Spec
		if binding.Labels == nil {
			binding.Labels = map[string]string{}
		}
		binding.Labels["app.kubernetes.io/managed-by"] = "operator-certification-operator"
		return setOwner(binding, owner, cl)
	})
	return err
}

// ensureWithOwner applies an object with the CRD ownerReference. If the write
// is forbidden (for example when delete on the object is not granted, which
// OwnerReferencesPermissionEnforcement requires for setting an ownerReference),
// it is retried without the ownerReference so enforcement never depends on
// the cleanup. The ownership failure is returned separately.
func ensureWithOwner(owner *metav1.PartialObjectMetadata, apply func(*metav1.PartialObjectMetadata) error) (error, error) {
	err := apply(owner)
	if owner != nil && apierrors.IsForbidden(err) {
		return apply(nil), err
	}
	return err, nil
}

// Ensure creates or updates the policy and binding, adopting objects that an
// administrator applied manually, and makes the OperatorPipeline CRD their
// owner. Ownership is best effort: if the CRD cannot be read or the
// ownerReference cannot be set, the policy is still enforced and the error is
// returned so ownership is retried on the next run.
func Ensure(ctx context.Context, cl client.Client, reader client.Reader, mapper meta.RESTMapper, podNamespace string) error {
	if !Supported(mapper) {
		return ErrNotSupported
	}

	owner, ownerErr := crdOwner(ctx, reader)
	if ownerErr != nil {
		ownerErr = fmt.Errorf("reading CustomResourceDefinition %s: %w", CRDName, ownerErr)
	}

	err, policyOwnerErr := ensureWithOwner(owner, func(o *metav1.PartialObjectMetadata) error {
		return ensurePolicy(ctx, cl, podNamespace, o)
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("ensuring ValidatingAdmissionPolicy: %w", err)
	}

	err, bindingOwnerErr := ensureWithOwner(owner, func(o *metav1.PartialObjectMetadata) error {
		return ensureBinding(ctx, cl, o)
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("ensuring ValidatingAdmissionPolicyBinding: %w", err)
	}

	if err := errors.Join(ownerErr, policyOwnerErr, bindingOwnerErr); err != nil {
		return fmt.Errorf("admission policy enforced, but CRD ownership not set: %w", err)
	}
	return nil
}

// Runnable periodically reconciles the admission policy. It is a no-op on
// clusters without the API, and starts enforcing after an upgrade.
type Runnable struct {
	Client client.Client
	// Reader is an uncached reader, used to look up the owning CRD.
	Reader       client.Reader
	Mapper       meta.RESTMapper
	PodNamespace string
	Log          logr.Logger
	Interval     time.Duration
}

var _ interface {
	Start(context.Context) error
} = (*Runnable)(nil)

// NeedLeaderElection keeps a single replica managing the policy.
func (r *Runnable) NeedLeaderElection() bool { return true }

// Start runs the ensure loop until the context is cancelled.
func (r *Runnable) Start(ctx context.Context) error {
	interval := r.Interval
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	log := r.Log.WithName("admission_policy").WithValues("policy", PolicyName)
	loggedNotSupported := false
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := Ensure(ctx, r.Client, r.Reader, r.Mapper, r.PodNamespace); err != nil {
			if !errors.Is(err, ErrNotSupported) {
				log.Error(err, "failed to ensure admission policy; will retry")
			} else if !loggedNotSupported {
				log.V(1).Info("ValidatingAdmissionPolicy v1 API not available; " +
					"skipping the OperatorPipeline admission policy until the API is served")
				loggedNotSupported = true
			}
		} else {
			loggedNotSupported = false
			log.Info("admission policy ensured")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
