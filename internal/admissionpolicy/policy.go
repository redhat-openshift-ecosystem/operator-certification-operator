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

	// DefaultPodNamespace is the namespace of an AllNamespaces install when
	// POD_NAMESPACE is not set.
	DefaultPodNamespace = "openshift-operators"

	denialMessage = "OperatorPipeline writes require cluster administrative privileges."
)

// ErrNotSupported indicates the cluster does not serve the
// ValidatingAdmissionPolicy API (OpenShift < 4.17).
var ErrNotSupported = errors.New("ValidatingAdmissionPolicy API not served by the cluster")

var vapGroupKind = schema.GroupKind{Group: "admissionregistration.k8s.io", Kind: "ValidatingAdmissionPolicy"}

// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch;create;update;patch

// PodNamespace returns the namespace the operator is running in.
func PodNamespace() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return DefaultPodNamespace
}

// expression builds the CEL validation. The controller exemption uses the
// runtime namespace so the policy keeps working for installs outside
// openshift-operators. The namespace controller is exempt only while the
// namespace is terminating, so deleting a namespace that contains an
// OperatorPipeline is not blocked.
func expression(podNamespace string) string {
	return fmt.Sprintf(`(authorizer.group('rbac.authorization.k8s.io')`+
		`.resource('clusterrolebindings').check('create').allowed() &&`+
		` authorizer.group('rbac.authorization.k8s.io')`+
		`.resource('clusterroles').name('cluster-admin').check('bind').allowed())`+
		` || (request.operation == 'UPDATE' &&`+
		` request.userInfo.username == 'system:serviceaccount:%s:%s' &&`+
		` has(object.spec) && has(oldObject.spec) && object.spec == oldObject.spec)`+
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
					Message:    denialMessage,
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

// Supported reports whether the API server serves ValidatingAdmissionPolicy.
func Supported(mapper meta.RESTMapper) bool {
	_, err := mapper.RESTMapping(vapGroupKind)
	return err == nil
}

// Ensure creates or updates the policy and binding, adopting objects that an
// administrator applied manually.
func Ensure(ctx context.Context, cl client.Client, mapper meta.RESTMapper, podNamespace string) error {
	if !Supported(mapper) {
		return ErrNotSupported
	}

	policy := desiredPolicy(podNamespace)
	_, err := controllerutil.CreateOrUpdate(ctx, cl, policy, func() error {
		policy.Spec = desiredPolicy(podNamespace).Spec
		if policy.Labels == nil {
			policy.Labels = map[string]string{}
		}
		policy.Labels["app.kubernetes.io/managed-by"] = "operator-certification-operator"
		return nil
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("ensuring ValidatingAdmissionPolicy: %w", err)
	}

	binding := desiredBinding()
	_, err = controllerutil.CreateOrUpdate(ctx, cl, binding, func() error {
		binding.Spec = desiredBinding().Spec
		if binding.Labels == nil {
			binding.Labels = map[string]string{}
		}
		binding.Labels["app.kubernetes.io/managed-by"] = "operator-certification-operator"
		return nil
	})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("ensuring ValidatingAdmissionPolicyBinding: %w", err)
	}
	return nil
}

// Runnable periodically reconciles the admission policy. It is a no-op on
// clusters without the API, and starts enforcing after an upgrade.
type Runnable struct {
	Client       client.Client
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
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := Ensure(ctx, r.Client, r.Mapper, r.PodNamespace); err != nil {
			if errors.Is(err, ErrNotSupported) {
				log.V(1).Info("ValidatingAdmissionPolicy API not available (OpenShift < 4.17); skipping OperatorPipeline admission policy")
			} else {
				log.Error(err, "failed to ensure admission policy; will retry")
			}
		} else {
			log.Info("admission policy ensured")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
